package server

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/guard"
)

// SystemPressureLevel classifies current host resource load for adaptive
// scheduling and backpressure under 1000+ concurrent workers.
type SystemPressureLevel int32

const (
	PressureNormal   SystemPressureLevel = 0 // CPU < 85%, Mem < 80%, Disk < 85%
	PressureElevated SystemPressureLevel = 1 // CPU >= 85%, Mem >= 80%, or Disk >= 85% / free < 5GiB
	// PressureCritical 只由内存/磁盘触发：这两项会直接导致 cgroup OOM 或写满磁盘。
	// CPU 高只代表机器忙（吞吐变慢），不会杀死进程 —— 若让 CPU 单独升到 critical，
	// 4 核小机器上跑几十个 agent 时 CPU 长期 95%+ 会把意图派发永久锁死在暂停态，
	// 实测把网关并发从 50+ 压到 ~20。
	PressureCritical SystemPressureLevel = 2
)

const (
	diskElevatedFreeBytes = 5 << 30 // 5 GiB
	diskCriticalFreeBytes = 3 << 30 // 3 GiB
	diskRecoverFreeBytes  = 6 << 30 // 6 GiB
	diskEmergencyCooldown = 60 * time.Second

	// CPU 触发/回落线。85% 才算真饱和；70% 以下才认为恢复。
	cpuElevatedPct = 85.0
	cpuRecoverPct  = 70.0

	// 压力状态防抖：升级要连续 N 次采样一致，降级还要额外满足最小停留时间，
	// 否则 2s 采样会在阈值附近每轮翻转（实测 21 小时翻转 4000+ 次）。
	pressureEscalateSamples = 2
	pressureRecoverSamples  = 3
	pressureRecoverDwell    = 20 * time.Second
)

func (l SystemPressureLevel) String() string {
	switch l {
	case PressureElevated:
		return "elevated"
	case PressureCritical:
		return "critical"
	default:
		return "normal"
	}
}

// adaptivePressure tracks host CPU/memory pressure sampled by sysinfo and
// translates it into smooth, hysteresis-guarded scheduling knobs:
//   - guard.Policy.SetPressureCap: dynamically throttles local subprocess
//     concurrency during CPU/RAM spikes while keeping LLM-waiting workers alive.
//   - taskDispatcher dispatch ceiling: slows new intent dispatch under critical
//     pressure instead of piling 1000+ fresh worker contexts onto an OOM host.
//   - traffic recording backpressure: skips noisy static/non-critical captures
//     when host memory/disk is saturated.
type adaptivePressure struct {
	level atomic.Int32

	mu                sync.Mutex
	lanes             []*guard.Policy
	lastLogged        SystemPressureLevel
	reasons           []string
	diskEmergencyHook func(critical bool)
	lastDiskEmergency time.Time

	// 防抖状态：连续 pressureEscalateSamples / pressureRecoverSamples 次采样
	// 指向同一目标等级才真正切换，避免在阈值附近每 2 秒翻转一次。
	pendingLevel SystemPressureLevel
	pendingCount int
	lastChange   time.Time
}

var sysPressure adaptivePressure

func (p *adaptivePressure) Level() SystemPressureLevel {
	return SystemPressureLevel(p.level.Load())
}

// Snapshot returns the current pressure level string and active trigger reasons
// for UI display (e.g. top-bar backpressure badge).
func (p *adaptivePressure) Snapshot() (level string, reasons []string) {
	lvl := p.Level()
	p.mu.Lock()
	if len(p.reasons) > 0 {
		reasons = append([]string(nil), p.reasons...)
	}
	p.mu.Unlock()
	if reasons == nil {
		reasons = []string{}
	}
	return lvl.String(), reasons
}

// RegisterDiskEmergencyHook registers a callback invoked (rate-limited to once
// per minute) whenever disk free space drops into the elevated/critical zone.
func (p *adaptivePressure) RegisterDiskEmergencyHook(fn func(critical bool)) {
	p.mu.Lock()
	p.diskEmergencyHook = fn
	p.mu.Unlock()
}

// RegisterLane wires a global command lane so host pressure updates adjust its
// effective subprocess concurrency cap automatically.
func (p *adaptivePressure) RegisterLane(lane *guard.Policy) {
	if lane == nil {
		return
	}
	p.mu.Lock()
	for _, existing := range p.lanes {
		if existing == lane {
			p.mu.Unlock()
			return
		}
	}
	p.lanes = append(p.lanes, lane)
	p.mu.Unlock()
}

// evaluatePressure computes the next pressure level from CPU/RAM with hysteresis.
func evaluatePressure(prev SystemPressureLevel, cpuPct, memPct float64) SystemPressureLevel {
	return evaluatePressureWithDisk(prev, cpuPct, memPct, 0, 0, 0)
}

// evaluatePressureWithDisk evaluates CPU, container/host RAM, and disk saturation
// with hysteresis so a full disk or a container about to hit its cgroup limit pauses
// new intent dispatch before the kernel starts killing processes.
//
// CPU 单独不会升到 critical：高 CPU 只是吞吐变慢，不会 OOM 也不会毁盘，
// 用它来暂停派发会在小机器高负载时把整个系统锁死（实测网关并发从 50+ 掉到 ~20）。
func evaluatePressureWithDisk(prev SystemPressureLevel, cpuPct, memPct, diskPct float64, diskTotal, diskFree uint64) SystemPressureLevel {
	diskLowCritical := diskTotal > 0 && (diskPct >= 92 || diskFree < diskCriticalFreeBytes)
	diskLowElevated := diskTotal > 0 && (diskPct >= 85 || diskFree < diskElevatedFreeBytes)
	diskStayCritical := diskTotal > 0 && (diskPct >= 88 || diskFree < 4<<30)
	diskStayElevated := diskTotal > 0 && (diskPct >= 80 || diskFree < diskRecoverFreeBytes)

	// Critical：内存/磁盘进入危险区（会 OOM / 会写满盘）。
	if memPct >= 90 || diskLowCritical {
		return PressureCritical
	}
	if prev == PressureCritical && (memPct >= 85 || diskStayCritical) {
		return PressureCritical
	}
	// Elevated：CPU 真饱和、内存偏高或磁盘吃紧。
	if cpuPct >= cpuElevatedPct || memPct >= 80 || diskLowElevated {
		return PressureElevated
	}
	// Hysteresis band for recovery → Normal
	if prev == PressureElevated && (cpuPct >= cpuRecoverPct || memPct >= 72 || diskStayElevated) {
		return PressureElevated
	}
	if prev == PressureCritical && (cpuPct >= cpuRecoverPct || memPct >= 72 || diskStayElevated) {
		return PressureElevated
	}
	return PressureNormal
}

// resolveLevel applies sample debounce + minimum dwell on top of the raw evaluation
// so 2s sampling noise near a threshold does not flap the scheduler.
func (p *adaptivePressure) resolveLevel(raw SystemPressureLevel) SystemPressureLevel {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur := SystemPressureLevel(p.level.Load())
	if raw == cur {
		p.pendingLevel, p.pendingCount = cur, 0
		return cur
	}
	if raw == p.pendingLevel {
		p.pendingCount++
	} else {
		p.pendingLevel, p.pendingCount = raw, 1
	}
	need := pressureEscalateSamples
	if raw < cur {
		need = pressureRecoverSamples
		if time.Since(p.lastChange) < pressureRecoverDwell {
			return cur // 刚升级过，先稳定一会儿再降级
		}
	}
	if p.pendingCount < need {
		return cur
	}
	p.pendingLevel, p.pendingCount = cur, 0
	p.lastChange = time.Now()
	return raw
}

// pressureReasons formats concise human-readable causes for non-normal pressure.
func pressureReasons(snap SystemResources, level SystemPressureLevel) []string {
	if level == PressureNormal {
		return nil
	}
	var reasons []string
	if snap.CPU.Percent >= cpuRecoverPct {
		reasons = append(reasons, fmt.Sprintf("CPU %.0f%%", snap.CPU.Percent))
	}
	if snap.Memory.Percent >= 80 {
		reasons = append(reasons, fmt.Sprintf("内存 %.0f%%", snap.Memory.Percent))
	}
	if snap.Disk.Total > 0 && (snap.Disk.Percent >= 85 || snap.Disk.Free < diskElevatedFreeBytes) {
		reasons = append(reasons, fmt.Sprintf("磁盘 %.0f%%（剩 %.1fGB）", snap.Disk.Percent, float64(snap.Disk.Free)/float64(1<<30)))
	}
	return reasons
}

// Update ingests a fresh resource snapshot and updates registered command lanes.
func (p *adaptivePressure) Update(snap SystemResources) {
	prev := p.Level()
	raw := evaluatePressureWithDisk(prev, snap.CPU.Percent, snap.Memory.Percent, snap.Disk.Percent, snap.Disk.Total, snap.Disk.Free)
	next := p.resolveLevel(raw)
	p.level.Store(int32(next))

	memTight := snap.Memory.Percent >= 80
	diskCritical := snap.Disk.Total > 0 && (snap.Disk.Percent >= 92 || snap.Disk.Free < diskCriticalFreeBytes)
	diskTight := diskCritical || (snap.Disk.Total > 0 && (snap.Disk.Percent >= 85 || snap.Disk.Free < diskElevatedFreeBytes))
	// CPU 单独驱动的 elevated 只用轻度限流（保留 3/4 本地命令额度）；内存/磁盘吃紧才砍半。
	cpuOnly := !memTight && !diskTight
	reasons := pressureReasons(snap, next)

	p.mu.Lock()
	lanes := make([]*guard.Policy, len(p.lanes))
	copy(lanes, p.lanes)
	logged := p.lastLogged
	if next != logged {
		p.lastLogged = next
	}
	p.reasons = reasons
	var triggerDiskHook func(bool)
	if diskTight && p.diskEmergencyHook != nil && time.Since(p.lastDiskEmergency) >= diskEmergencyCooldown {
		p.lastDiskEmergency = time.Now()
		triggerDiskHook = p.diskEmergencyHook
	}
	p.mu.Unlock()

	if next != logged {
		log.Printf("[scheduler] 系统压力状态切换: %s → %s (CPU=%.1f%% Mem=%.1f%% Disk=%.1f%% Free=%.1fGB Heap=%.1fMB Goroutines=%d)",
			logged, next, snap.CPU.Percent, snap.Memory.Percent, snap.Disk.Percent, float64(snap.Disk.Free)/float64(1<<30), snap.Process.HeapMB, snap.Process.Goroutines)
	}
	if triggerDiskHook != nil {
		go triggerDiskHook(diskCritical)
	}

	for _, lane := range lanes {
		baseMax := lane.Stats().Max
		if baseMax <= 0 {
			continue
		}
		switch next {
		case PressureNormal:
			lane.SetPressureCap(0)
		case PressureElevated:
			capN := baseMax / 2
			if cpuOnly {
				capN = baseMax * 3 / 4
			}
			if capN < 2 {
				capN = 2
			}
			lane.SetPressureCap(capN)
		case PressureCritical:
			capN := baseMax / 4
			if capN < 1 {
				capN = 1
			}
			lane.SetPressureCap(capN)
		}
	}
}

// dispatchLimitForPressure scales a dispatcher's per-batch claim ceiling based on
// current host/container pressure.
//
// 只有 critical（内存/磁盘危险）才暂停派发。elevated 只放缓单批领取节奏 ——
// 之前在 elevated 下把单任务在跑意图数压到 max(totalWorkers/2,1)，对 workers=3
// 的小池等于每任务只留 1 条在跑，把几十个任务的网关并发从 50+ 压到 ~20。
func dispatchLimitForPressure(want, activeWorkers, totalWorkers int, level SystemPressureLevel) (claimLimit int, pause bool) {
	switch level {
	case PressureCritical:
		// 容器内存 / 磁盘进入危险区：停止领取新意图，让在跑的 worker 平滑收尾，
		// 避免继续堆积 context 把 cgroup 顶进 OOM 或把盘写满。
		return 0, true
	case PressureElevated:
		if want > 32 {
			want = 32
		}
		return want, false
	default:
		return want, false
	}
}
