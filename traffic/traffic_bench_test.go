package traffic

import (
	"fmt"
	"sync"
	"testing"
)

// TestTrafficRecord300WorkersConcurrent verifies that 300 concurrent goroutines
// recording HTTP flows through the async batched writer never drop, deadlock, or
// fail SQLite locking, and Flush() makes every record immediately queryable.
func TestTrafficRecord300WorkersConcurrent(t *testing.T) {
	tr, _ := openTraffic(t)

	const workers = 300
	const flowsPerWorker = 5
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < flowsPerWorker; j++ {
				tr.record(newFlow(
					fmt.Sprintf("svc-%d.internal", id%20),
					"POST",
					fmt.Sprintf("/api/v1/probe/%d/%d", id, j),
					[]byte(`{"probe":true}`),
					[]byte(`{"status":"ok"}`),
				))
			}
		}(w)
	}
	wg.Wait()
	tr.Flush()

	want := workers * flowsPerWorker
	got, err := tr.Count()
	if err != nil {
		t.Fatalf("Count(): %v", err)
	}
	if got != want {
		t.Fatalf("Count() = %d, want %d", got, want)
	}
}

func BenchmarkTrafficRecordBatched(b *testing.B) {
	dir := b.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer tr.Close()

	flow := newFlow(
		"api.example.com",
		"POST",
		"/v1/items",
		[]byte(`{"id":1,"action":"probe"}`),
		[]byte(`{"ok":true,"items":[1,2,3]}`),
	)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tr.record(flow)
	}
	tr.Flush()
}
