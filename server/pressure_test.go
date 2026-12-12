package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/guard"
)

func TestEvaluatePressureHysteresis(t *testing.T) {
	// Normal load stays normal.
	if got := evaluatePressure(PressureNormal, 40, 50); got != PressureNormal {
		t.Fatalf("expected Normal, got %v", got)
	}
	// Escalate to Elevated at CPU 78%.
	if got := evaluatePressure(PressureNormal, 78, 50); got != PressureElevated {
		t.Fatalf("expected Elevated, got %v", got)
	}
	// Hysteresis: CPU drops to 70% stays Elevated (doesn't flap).
	if got := evaluatePressure(PressureElevated, 70, 50); got != PressureElevated {
		t.Fatalf("expected hysteresis Elevated at 70%%, got %v", got)
	}
	// Drops below 65% recovers to Normal.
	if got := evaluatePressure(PressureElevated, 60, 50); got != PressureNormal {
		t.Fatalf("expected Normal recovery at 60%%, got %v", got)
	}
	// Escalate to Critical at Mem 92%.
	if got := evaluatePressure(PressureElevated, 50, 92); got != PressureCritical {
		t.Fatalf("expected Critical at Mem 92%%, got %v", got)
	}
	// Critical recovers via Elevated when Mem drops to 78%.
	if got := evaluatePressure(PressureCritical, 50, 78); got != PressureElevated {
		t.Fatalf("expected Critical -> Elevated at Mem 78%%, got %v", got)
	}
}

func TestAdaptivePressureThrottlesLaneAndDispatch(t *testing.T) {
	var p adaptivePressure
	lane := guard.NewPolicy(32, 0, false)
	p.RegisterLane(lane)

	var snap SystemResources
	snap.CPU.Percent = 82
	snap.Memory.Percent = 60
	p.Update(snap)
	if got := lane.Stats().EffectiveMax; got != 16 {
		t.Fatalf("Elevated pressure should halve lane cap (32->16), got %d", got)
	}

	snap.CPU.Percent = 94
	p.Update(snap)
	if got := lane.Stats().EffectiveMax; got != 8 {
		t.Fatalf("Critical pressure should quarter lane cap (32->8), got %d", got)
	}

	// Critical dispatch pacing: pause once activeWorkers >= 25% of 1000 (250).
	if limit, paused := dispatchLimitForPressure(200, 300, 1000, PressureCritical); !paused || limit != 0 {
		t.Fatalf("expected critical dispatch pause when active=300/1000, got limit=%d paused=%v", limit, paused)
	}
	// Below floor (100/1000): allow small paced batch <= 16.
	if limit, paused := dispatchLimitForPressure(200, 100, 1000, PressureCritical); paused || limit != 16 {
		t.Fatalf("expected paced batch 16 under critical below floor, got limit=%d paused=%v", limit, paused)
	}
	// Elevated: cap batch to 64.
	if limit, paused := dispatchLimitForPressure(256, 200, 1000, PressureElevated); paused || limit != 64 {
		t.Fatalf("expected elevated batch cap 64, got limit=%d paused=%v", limit, paused)
	}

	// Recover to Normal -> full lane capacity restored.
	snap.CPU.Percent = 30
	snap.Memory.Percent = 40
	p.Update(snap)
	if got := lane.Stats().EffectiveMax; got != 32 {
		t.Fatalf("Normal recovery should restore lane cap to 32, got %d", got)
	}
}

func TestGuardPolicy1000WorkersFIFONoThunderingHerd(t *testing.T) {
	lane := guard.NewPolicy(16, 0, false)
	const workers = 1000
	var active atomic.Int32
	var peak atomic.Int32
	var done atomic.Int32

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			if err := lane.Acquire(context.Background()); err != nil {
				t.Errorf("Acquire failed: %v", err)
				return
			}
			cur := active.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(200 * time.Microsecond)
			active.Add(-1)
			lane.Release()
			done.Add(1)
		}()
	}
	wg.Wait()

	if done.Load() != workers {
		t.Fatalf("completed %d/%d workers", done.Load(), workers)
	}
	if peak.Load() > 16 {
		t.Fatalf("peak concurrency %d exceeded limit 16", peak.Load())
	}
	st := lane.Stats()
	if st.InUse != 0 || st.Waiting != 0 {
		t.Fatalf("leaked slot/waiter after drain: inUse=%d waiting=%d", st.InUse, st.Waiting)
	}
}

func BenchmarkGuardPolicy1000WorkersFIFO(b *testing.B) {
	lane := guard.NewPolicy(32, 0, false)
	b.SetParallelism(1000)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ctx := context.Background()
		for pb.Next() {
			_ = lane.Acquire(ctx)
			lane.Release()
		}
	})
}
