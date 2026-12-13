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
	PressureNormal   SystemPressureLevel = 0 // CPU < 75%, Mem < 80%, Disk < 85%
	PressureElevated SystemPressureLevel = 1 // CPU >= 75%, Mem >= 80%, or Disk >= 85% / free < 5GiB
	PressureCritical SystemPressureLevel = 2 // CPU >= 90%, Mem >= 90%, or Disk >= 92% / free < 3GiB
)

const (
	diskElevatedFreeBytes = 5 << 30 // 5 GiB
	diskCriticalFreeBytes = 3 << 30 // 3 GiB
	diskRecoverFreeBytes  = 6 << 30 // 6 GiB
	diskEmergencyCooldown = 60 * time.Second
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
// with hysteresis so disk-full spikes also trigger emergency cleanup and pause
// new intent dispatch before the filesystem hits 100%.
func evaluatePressureWithDisk(prev SystemPressureLevel, cpuPct, memPct, diskPct float64, diskTotal, diskFree uint64) SystemPressureLevel {
	diskLowCritical := diskTotal > 0 && (diskPct >= 92 || diskFree < diskCriticalFreeBytes)
	diskLowElevated := diskTotal > 0 && (diskPct >= 85 || diskFree < diskElevatedFreeBytes)
	diskStayCritical := diskTotal > 0 && (diskPct >= 88 || diskFree < 4<<30)
	diskStayElevated := diskTotal > 0 && (diskPct >= 80 || diskFree < diskRecoverFreeBytes)

	// Escalation thresholds
	if cpuPct >= 90 || memPct >= 90 || diskLowCritical {
		return PressureCritical
	}
	if cpuPct >= 75 || memPct >= 80 || diskLowElevated {
		if prev == PressureCritical && (cpuPct >= 82 || memPct >= 85 || diskStayCritical) {
			return PressureCritical
		}
		return PressureElevated
	}
	// Hysteresis band for recovery from Elevated/Critical → Normal
	if prev == PressureElevated && (cpuPct >= 65 || memPct >= 72 || diskStayElevated) {
		return PressureElevated
	}
	if prev == PressureCritical && (cpuPct >= 65 || memPct >= 72 || diskStayElevated) {
		return PressureElevated
	}
	return PressureNormal
}

// pressureReasons formats concise human-readable causes for non-normal pressure.
func pressureReasons(snap SystemResources, level SystemPressureLevel) []string {
	if level == PressureNormal {
		return nil
	}
	var reasons []string
	if snap.CPU.Percent >= 75 {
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
	next := evaluatePressureWithDisk(prev, snap.CPU.Percent, snap.Memory.Percent, snap.Disk.Percent, snap.Disk.Total, snap.Disk.Free)
	p.level.Store(int32(next))

	diskCritical := snap.Disk.Total > 0 && (snap.Disk.Percent >= 92 || snap.Disk.Free < diskCriticalFreeBytes)
	diskTight := diskCritical || (snap.Disk.Total > 0 && (snap.Disk.Percent >= 85 || snap.Disk.Free < diskElevatedFreeBytes))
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

// dispatchLimitForPressure scales a dispatcher's per-batch claim ceiling and
// active worker target based on current host/container pressure, ensuring smooth
// queueing instead of memory/CPU runaway — both for single large pools (1000+
// workers) and many concurrent small-pool tasks (e.g. 40 tasks × 3 workers).
func dispatchLimitForPressure(want, activeWorkers, totalWorkers int, level SystemPressureLevel) (claimLimit int, pause bool) {
	switch level {
	case PressureCritical:
		// Under critical pressure (>=90% CPU or container RAM), stop launching
		// brand-new intents across all tasks so running workers can drain and
		// free memory/CPU instead of piling on into cgroup OOM.
		return 0, true
	case PressureElevated:
		// Under elevated pressure (>=75% CPU or >=80% RAM), cap active workers
		// per task to half of pool capacity (min 1) and pace batch claims.
		target := max(totalWorkers/2, 1)
		if activeWorkers >= target {
			return 0, true
		}
		remain := target - activeWorkers
		if want > remain {
			want = remain
		}
		if want > 32 {
			want = 32
		}
		return want, false
	default:
		return want, false
	}
}
