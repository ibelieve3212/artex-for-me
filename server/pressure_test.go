package server

import (
	"context"
	"os"
	"path/filepath"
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
	// Disk watermark pressure: >=85% or <5GiB free -> Elevated; >=92% or <3GiB free -> Critical.
	if got := evaluatePressureWithDisk(PressureNormal, 20, 30, 86, 60<<30, 8<<30); got != PressureElevated {
		t.Fatalf("expected Elevated at Disk 86%%, got %v", got)
	}
	if got := evaluatePressureWithDisk(PressureNormal, 20, 30, 70, 60<<30, 4<<30); got != PressureElevated {
		t.Fatalf("expected Elevated at Disk free 4GiB, got %v", got)
	}
	if got := evaluatePressureWithDisk(PressureElevated, 20, 30, 93, 60<<30, 4<<30); got != PressureCritical {
		t.Fatalf("expected Critical at Disk 93%%, got %v", got)
	}
	if got := evaluatePressureWithDisk(PressureNormal, 20, 30, 80, 60<<30, 2<<30); got != PressureCritical {
		t.Fatalf("expected Critical at Disk free 2GiB, got %v", got)
	}
	if got := evaluatePressureWithDisk(PressureCritical, 20, 30, 50, 60<<30, 20<<30); got != PressureNormal {
		t.Fatalf("expected Normal when Disk recovers to 50%% / 20GiB free, got %v", got)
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

	// Critical dispatch pacing: pause brand-new claims for both large (1000) and small (3) pools.
	if limit, paused := dispatchLimitForPressure(200, 300, 1000, PressureCritical); !paused || limit != 0 {
		t.Fatalf("expected critical dispatch pause when active=300/1000, got limit=%d paused=%v", limit, paused)
	}
	if limit, paused := dispatchLimitForPressure(2, 1, 3, PressureCritical); !paused || limit != 0 {
		t.Fatalf("expected critical dispatch pause for small pool active=1/3, got limit=%d paused=%v", limit, paused)
	}
	if limit, paused := dispatchLimitForPressure(3, 0, 3, PressureCritical); !paused || limit != 0 {
		t.Fatalf("expected critical dispatch pause even when active=0/3, got limit=%d paused=%v", limit, paused)
	}
	// Elevated: cap active workers to half of pool (min 1) and pace batch <= 32.
	if limit, paused := dispatchLimitForPressure(256, 200, 1000, PressureElevated); paused || limit != 32 {
		t.Fatalf("expected elevated batch cap 32 for 200/1000, got limit=%d paused=%v", limit, paused)
	}
	if limit, paused := dispatchLimitForPressure(256, 500, 1000, PressureElevated); !paused || limit != 0 {
		t.Fatalf("expected elevated pause once active reaches half pool (500/1000), got limit=%d paused=%v", limit, paused)
	}
	// Small pool (workers=3) under Elevated: target=1, pause when active>=1, allow 1 when active=0.
	if limit, paused := dispatchLimitForPressure(2, 1, 3, PressureElevated); !paused || limit != 0 {
		t.Fatalf("expected elevated pause for small pool active=1/3, got limit=%d paused=%v", limit, paused)
	}
	if limit, paused := dispatchLimitForPressure(3, 0, 3, PressureElevated); paused || limit != 1 {
		t.Fatalf("expected elevated allow 1 for small pool active=0/3, got limit=%d paused=%v", limit, paused)
	}

	// Recover to Normal -> full lane capacity restored.
	snap.CPU.Percent = 30
	snap.Memory.Percent = 40
	p.Update(snap)
	if got := lane.Stats().EffectiveMax; got != 32 {
		t.Fatalf("Normal recovery should restore lane cap to 32, got %d", got)
	}
	if lvl, reasons := p.Snapshot(); lvl != "normal" || len(reasons) != 0 {
		t.Fatalf("expected normal snapshot with empty reasons, got lvl=%q reasons=%v", lvl, reasons)
	}

	// Disk critical triggers Snapshot reasons and critical disk emergency hook.
	var hookCritical atomic.Bool
	hookDone := make(chan struct{}, 1)
	p.RegisterDiskEmergencyHook(func(critical bool) {
		hookCritical.Store(critical)
		select {
		case hookDone <- struct{}{}:
		default:
		}
	})
	snap.Disk.Total = 60 << 30
	snap.Disk.Free = 2 << 30
	snap.Disk.Percent = 96
	p.Update(snap)
	if lvl, reasons := p.Snapshot(); lvl != "critical" || len(reasons) == 0 {
		t.Fatalf("expected critical snapshot with disk reason, got lvl=%q reasons=%v", lvl, reasons)
	}
	select {
	case <-hookDone:
		if !hookCritical.Load() {
			t.Fatal("expected disk emergency hook to receive critical=true")
		}
	case <-time.After(time.Second):
		t.Fatal("disk emergency hook was not invoked")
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

func TestContainerMemoryStatsCgroupV2AndV1(t *testing.T) {
	dir := t.TempDir()

	// cgroup v2: 2 GiB limit, 1.9 GiB current, 100 MiB inactive_file => ~1.8 GiB used.
	v2Max := filepath.Join(dir, "memory.max")
	v2Cur := filepath.Join(dir, "memory.current")
	v2Stat := filepath.Join(dir, "memory.stat")
	_ = os.WriteFile(v2Max, []byte("2147483648\n"), 0644)
	_ = os.WriteFile(v2Cur, []byte("2040109465\n"), 0644)
	_ = os.WriteFile(v2Stat, []byte("anon 1700000000\ninactive_file 104857600\n"), 0644)

	used, lim, ok := readContainerMemoryFrom(v2Max, v2Cur, v2Stat, "", "", "")
	if !ok {
		t.Fatal("expected cgroup v2 stats to parse")
	}
	if lim != 2147483648 {
		t.Fatalf("unexpected limit %d", lim)
	}
	if used != 2040109465-104857600 {
		t.Fatalf("expected working-set used %d, got %d", 2040109465-104857600, used)
	}

	// cgroup v2 unlimited ("max") falls back to v1.
	_ = os.WriteFile(v2Max, []byte("max\n"), 0644)
	v1Lim := filepath.Join(dir, "memory.limit_in_bytes")
	v1Use := filepath.Join(dir, "memory.usage_in_bytes")
	v1Stat := filepath.Join(dir, "v1.stat")
	_ = os.WriteFile(v1Lim, []byte("4294967296\n"), 0644)
	_ = os.WriteFile(v1Use, []byte("3221225472\n"), 0644)
	_ = os.WriteFile(v1Stat, []byte("total_inactive_file 268435456\n"), 0644)

	used, lim, ok = readContainerMemoryFrom(v2Max, v2Cur, v2Stat, v1Lim, v1Use, v1Stat)
	if !ok || lim != 4294967296 || used != 3221225472-268435456 {
		t.Fatalf("unexpected v1 fallback: ok=%v used=%d lim=%d", ok, used, lim)
	}

	// cgroup v1 unlimited (~2^63-4096) returns ok=false.
	_ = os.WriteFile(v1Lim, []byte("9223372036854771712\n"), 0644)
	if _, _, ok = readContainerMemoryFrom(v2Max, v2Cur, v2Stat, v1Lim, v1Use, v1Stat); ok {
		t.Fatal("expected unlimited v1 sentinel to return ok=false")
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
