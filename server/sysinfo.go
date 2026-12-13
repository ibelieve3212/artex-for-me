package server

// 系统资源采集：CPU / 内存 / 磁盘 + 近 1 分钟的采样走势。
//
// 为什么留历史：仪表盘上只显示一个瞬时百分比，看不出"正在爬升"还是"一直这么高"。
// 内存从 40% 涨到 75% 和一直 75% 是两件事，前者要警惕泄漏。所以后台每 5 秒
// 采一个点，留最近 1 分钟（12 个点）给前端画迷你走势线。
//
// 采样在后台跑，HTTP 接口只读快照 —— 不能让一次请求等 CPU 采样
// （gopsutil 的 CPU 百分比需要两次采样间隔，阻塞式拿会卡 ~1 秒）。

import (
	"net/http"
	"runtime"
	"runtime/metrics"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
)

const (
	sysSampleInterval = 2 * time.Second
	sysSampleKeep     = 30 // 30 × 2s = 60s
)

// ResourceSample 是单个时间点的一组读数（给趋势线用）。
type ResourceSample struct {
	At      int64   `json:"at"`      // unix 秒
	CPU     float64 `json:"cpu"`     // 0-100
	Memory  float64 `json:"memory"`  // 0-100
	Disk    float64 `json:"disk"`    // 0-100
}

// SystemResources 是仪表盘要的一份完整快照。
type SystemResources struct {
	CPU struct {
		Percent float64   `json:"percent"`
		Cores   int       `json:"cores"`
		PerCore []float64 `json:"per_core"`
	} `json:"cpu"`
	Memory struct {
		Total   uint64  `json:"total"`
		Used    uint64  `json:"used"`
		Percent float64 `json:"percent"`
	} `json:"memory"`
	Disk struct {
		Path    string  `json:"path"`
		Total   uint64  `json:"total"`
		Used    uint64  `json:"used"`
		Free    uint64  `json:"free"`
		Percent float64 `json:"percent"`
	} `json:"disk"`
	Host struct {
		Uptime   uint64 `json:"uptime"`
		Hostname string `json:"hostname"`
		Platform string `json:"platform"`
	} `json:"host"`
	// Go 运行时自身占用（判断进程有没有异常膨胀）
	Process struct {
		HeapMB     float64 `json:"heap_mb"`
		Goroutines int     `json:"goroutines"`
	} `json:"process"`
	// 自适应背压状态（normal / elevated / critical）与触发原因，供前端顶栏展示。
	Pressure struct {
		Level   string   `json:"level"`
		Reasons []string `json:"reasons"`
	} `json:"pressure"`
	History []ResourceSample `json:"history"`
	At      int64            `json:"at"`
}

type sysSampler struct {
	mu           sync.RWMutex
	sampleMu     sync.Mutex // serializes cold-start / background sampleOnce calls
	latest       SystemResources
	history      []ResourceSample
	diskPath     string
	started      bool
	hostOnce     sync.Once
	hostname     string
	hostPlatform string
}

var sysInfo sysSampler

// diskPathFor 选择要监控的磁盘。
//
// 优先看程序所在的盘 —— 数据目录、二进制、日志都在那儿，
// 而那正是最容易被日志写满的地方。取不到就退回根目录。
func diskPathFor() string {
	if runtime.GOOS == "windows" {
		return "C:\\"
	}
	return "/"
}

// startSystemSampler 启动后台采样。幂等，重复调用不会起多个 goroutine。
func startSystemSampler(baseDir string) {
	sysInfo.mu.Lock()
	if sysInfo.started {
		sysInfo.mu.Unlock()
		return
	}
	sysInfo.started = true
	sysInfo.diskPath = diskPathFor()
	if runtime.GOOS == "windows" && len(baseDir) >= 2 && baseDir[1] == ':' {
		// D:\ARTEX → "D:\"，跟着数据盘走
		sysInfo.diskPath = baseDir[:2] + "\\"
	}
	sysInfo.mu.Unlock()

	go func() {
		// 先采一次把 CPU 基线建起来（gopsutil 的 Percent 需要间隔采样）
		_, _ = cpu.Percent(0, false)
		t := time.NewTicker(sysSampleInterval)
		defer t.Stop()
		for range t.C {
			sampleOnce()
		}
	}()
}

// sampleOnce 采一次并写入快照与历史。
func sampleOnce() {
	sysInfo.sampleMu.Lock()
	defer sysInfo.sampleMu.Unlock()

	var snap SystemResources

	// CPU：interval=0 表示"距上次调用以来"的平均占用，正好配 Ticker
	if pcts, err := cpu.Percent(0, false); err == nil && len(pcts) > 0 {
		snap.CPU.Percent = round1(pcts[0])
	}
	if per, err := cpu.Percent(0, true); err == nil {
		snap.CPU.PerCore = make([]float64, 0, len(per))
		for _, p := range per {
			snap.CPU.PerCore = append(snap.CPU.PerCore, round1(p))
		}
	}
	snap.CPU.Cores = runtime.NumCPU()

	if vm, err := mem.VirtualMemory(); err == nil {
		snap.Memory.Total = vm.Total
		snap.Memory.Used = vm.Used
		snap.Memory.Percent = round1(vm.UsedPercent)
	}
	// In container environments (Docker mem_limit), gopsutil reads host RAM while
	// the kernel OOM-kills at the cgroup limit. Prefer the tighter container limit
	// so dashboard display and adaptive backpressure react before cgroup OOM.
	if cgUsed, cgLim, ok := containerMemoryStats(); ok && (snap.Memory.Total == 0 || cgLim < snap.Memory.Total) {
		snap.Memory.Total = cgLim
		snap.Memory.Used = cgUsed
		snap.Memory.Percent = round1(float64(cgUsed) * 100 / float64(cgLim))
	}

	sysInfo.mu.RLock()
	dp := sysInfo.diskPath
	sysInfo.mu.RUnlock()
	if dp == "" {
		dp = diskPathFor()
	}
	if du, err := disk.Usage(dp); err == nil {
		snap.Disk.Path = dp
		snap.Disk.Total = du.Total
		snap.Disk.Used = du.Used
		snap.Disk.Free = du.Free
		snap.Disk.Percent = round1(du.UsedPercent)
	}

	if up, err := host.Uptime(); err == nil {
		snap.Host.Uptime = up
	}
	// Hostname and OS platform never change at runtime; cache once to avoid
	// repeated WMI/sysctl/proc queries every 5 seconds.
	sysInfo.hostOnce.Do(func() {
		if hi, err := host.Info(); err == nil {
			sysInfo.hostname = hi.Hostname
			sysInfo.hostPlatform = hi.Platform + " " + hi.PlatformVersion
		}
	})
	snap.Host.Hostname = sysInfo.hostname
	snap.Host.Platform = sysInfo.hostPlatform

	// Lock-free heap metric via runtime/metrics (avoids stop-the-world pause of
	// runtime.ReadMemStats under 300+ concurrent worker goroutines).
	var mSample [1]metrics.Sample
	mSample[0].Name = "/memory/classes/heap/objects:bytes"
	metrics.Read(mSample[:])
	if mSample[0].Value.Kind() == metrics.KindUint64 {
		snap.Process.HeapMB = round1(float64(mSample[0].Value.Uint64()) / 1024 / 1024)
	}
	snap.Process.Goroutines = runtime.NumGoroutine()

	now := time.Now()
	snap.At = now.Unix()

	// Feed live host pressure to the adaptive scheduler so local command lanes
	// and intent dispatchers throttle smoothly before the machine saturates.
	sysPressure.Update(snap)
	pLevel, pReasons := sysPressure.Snapshot()

	sysInfo.mu.Lock()
	snap.Pressure.Level = pLevel
	snap.Pressure.Reasons = pReasons
	sysInfo.latest = snap
	sysInfo.history = append(sysInfo.history, ResourceSample{
		At: now.Unix(), CPU: snap.CPU.Percent,
		Memory: snap.Memory.Percent, Disk: snap.Disk.Percent,
	})
	if len(sysInfo.history) > sysSampleKeep {
		sysInfo.history = sysInfo.history[len(sysInfo.history)-sysSampleKeep:]
	}
	hist := make([]ResourceSample, len(sysInfo.history))
	copy(hist, sysInfo.history)
	sysInfo.latest.History = hist
	sysInfo.mu.Unlock()
}

// systemResources 返回当前快照（含历史）。首次调用时同步采一次，避免空白。
func systemResources() SystemResources {
	sysInfo.mu.RLock()
	has := sysInfo.latest.At > 0
	out := sysInfo.latest
	sysInfo.mu.RUnlock()
	if !has {
		sampleOnce()
		sysInfo.mu.RLock()
		out = sysInfo.latest
		sysInfo.mu.RUnlock()
	}
	if out.History == nil {
		out.History = []ResourceSample{}
	}
	if out.CPU.PerCore == nil {
		out.CPU.PerCore = []float64{}
	}
	if out.Pressure.Level == "" {
		out.Pressure.Level = PressureNormal.String()
	}
	if out.Pressure.Reasons == nil {
		out.Pressure.Reasons = []string{}
	}
	return out
}

func round1(f float64) float64 {
	return float64(int(f*10+0.5)) / 10
}

// systemResourcesHandler 暴露给仪表盘。
func (s *Server) systemResourcesHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, systemResources())
}
