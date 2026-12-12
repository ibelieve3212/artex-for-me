package server

import (
	"log"
	"sync"
	"sync/atomic"

	"github.com/Autumn-27/artex/guard"
)

// SystemPressureLevel classifies current host resource load for adaptive
// scheduling and backpressure under 1000+ concurrent workers.
type SystemPressureLevel int32

const (
	PressureNormal   SystemPressureLevel = 0 // CPU < 75% and Mem < 80%
	PressureElevated SystemPressureLevel = 1 // CPU >= 75% or Mem >= 80%
	PressureCritical SystemPressureLevel = 2 // CPU >= 90% or Mem >= 90%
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

	mu       sync.Mutex
	lanes    []*guard.Policy
	lastLogged SystemPressureLevel
}

var sysPressure adaptivePressure

func (p *adaptivePressure) Level() SystemPressureLevel {
	return SystemPressureLevel(p.level.Load())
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

// Evaluate computes the next pressure level with hysteresis (higher threshold to
// escalate, lower threshold to recover) so brief spikes don't flap scheduling.
func evaluatePressure(prev SystemPressureLevel, cpuPct, memPct float64) SystemPressureLevel {
	// Escalation thresholds
	if cpuPct >= 90 || memPct >= 90 {
		return PressureCritical
	}
	if cpuPct >= 75 || memPct >= 80 {
		if prev == PressureCritical && (cpuPct >= 82 || memPct >= 85) {
			return PressureCritical
		}
		return PressureElevated
	}
	// Hysteresis band for recovery from Elevated → Normal
	if prev == PressureElevated && (cpuPct >= 65 || memPct >= 72) {
		return PressureElevated
	}
	if prev == PressureCritical && (cpuPct >= 65 || memPct >= 72) {
		return PressureElevated
	}
	return PressureNormal
}

// Update ingests a fresh resource snapshot and updates registered command lanes.
func (p *adaptivePressure) Update(snap SystemResources) {
	prev := p.Level()
	next := evaluatePressure(prev, snap.CPU.Percent, snap.Memory.Percent)
	p.level.Store(int32(next))

	p.mu.Lock()
	lanes := make([]*guard.Policy, len(p.lanes))
	copy(lanes, p.lanes)
	logged := p.lastLogged
	if next != logged {
		p.lastLogged = next
	}
	p.mu.Unlock()

	if next != logged {
		log.Printf("[scheduler] 系统压力状态切换: %s → %s (CPU=%.1f%% Mem=%.1f%% Heap=%.1fMB Goroutines=%d)",
			logged, next, snap.CPU.Percent, snap.Memory.Percent, snap.Process.HeapMB, snap.Process.Goroutines)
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
// active worker target based on current host pressure, ensuring smooth queueing
// instead of memory/CPU runaway under 1000+ workers.
func dispatchLimitForPressure(want, activeWorkers, totalWorkers int, level SystemPressureLevel) (claimLimit int, pause bool) {
	switch level {
	case PressureCritical:
		// Under critical pressure (>=90% CPU or RAM), stop launching brand-new
		// workers above 25% of pool capacity (min 32) and drain existing ones smoothly.
		floor := max(totalWorkers/4, 32)
		if activeWorkers >= floor {
			return 0, true
		}
		remain := floor - activeWorkers
		if want > remain {
			want = remain
		}
		if want > 16 {
			want = 16
		}
		return want, false
	case PressureElevated:
		// Under elevated pressure (>=75% CPU or >=80% RAM), pace batch claims to
		// at most 64 intents per round so ramp-up stays smooth.
		if want > 64 {
			want = 64
		}
		return want, false
	default:
		return want, false
	}
}
