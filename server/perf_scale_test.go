package server

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
)

func TestBroadcasterIntentIsolation300Workers(t *testing.T) {
	bc := NewBroadcaster()
	const workers = 300
	const eventsPerWorker = 10

	// Subscribe only to worker intent 42 and verify it receives only its own events
	// (no noise from the other 299 workers) and Detail is stripped.
	ch42, unsub42 := bc.SubscribeIntent("task-1", 42)
	defer unsub42()

	var wg sync.WaitGroup
	for w := 1; w <= workers; w++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for j := 0; j < eventsPerWorker; j++ {
				nid := id
				bc.Publish("task-1", pgdb.Activity{
					ID:     id*100 + int64(j),
					NodeID: &nid,
					Kind:   "tool_call",
					Detail: strings.Repeat("x", 4096),
				})
			}
		}(int64(w))
	}
	wg.Wait()

	received := 0
	for {
		select {
		case a := <-ch42:
			received++
			if a.NodeID == nil || *a.NodeID != 42 {
				t.Fatalf("intent subscriber leaked event from intent %v", a.NodeID)
			}
			if a.Detail != "" {
				t.Fatalf("expected Detail stripped on broadcast, got %d bytes", len(a.Detail))
			}
		default:
			goto done
		}
	}
done:
	if received != eventsPerWorker {
		t.Fatalf("expected %d events for intent 42, got %d", eventsPerWorker, received)
	}
}

func TestShortTTLCacheSingleflight300(t *testing.T) {
	cache := newShortTTLCache()
	var calls atomic.Int64
	gate := make(chan struct{})

	const n = 300
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			<-gate
			v, err := cache.GetOrDo("stats", 2*time.Second, func() (any, error) {
				calls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return "ok", nil
			})
			if err != nil || v != "ok" {
				t.Errorf("unexpected GetOrDo result: val=%v err=%v", v, err)
			}
		}()
	}
	close(gate)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected singleflight to collapse %d callers into 1 DB call, got %d", n, got)
	}
}

func TestGzipMiddlewareCompressesJSONAndBypassesSSE(t *testing.T) {
	payload := strings.Repeat(`{"id":1,"summary":"asset scan result"},`, 200)

	jsonHandler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	jsonHandler.ServeHTTP(rec, req)

	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	if rec.Body.Len() >= len(payload)/5 {
		t.Fatalf("expected strong compression: raw=%d gzip=%d", len(payload), rec.Body.Len())
	}
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decoded, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || string(decoded) != payload {
		t.Fatalf("gzip roundtrip mismatch: err=%v len=%d", err, len(decoded))
	}

	sseHandler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: ok\n\n")
	}))
	sseReq := httptest.NewRequest(http.MethodGet, "/api/tasks/1/activity/stream", nil)
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseRec := httptest.NewRecorder()
	sseHandler.ServeHTTP(sseRec, sseReq)
	if sseRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("expected SSE stream to bypass gzip, got %q", sseRec.Header().Get("Content-Encoding"))
	}
}

func TestLogSink300WorkersHighThroughput(t *testing.T) {
	sink := &logSinkT{cap: 1000, subs: map[chan LogLine]struct{}{}, out: io.Discard}

	const workers = 300
	const linesPerWorker = 20
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < linesPerWorker; j++ {
				_, _ = sink.Write([]byte(fmt.Sprintf("2026/12/13 12:00:00 [worker-%d] step %d\n", id, j)))
			}
		}(i)
	}
	wg.Wait()

	snap, _ := sink.recent(0, 1000)
	if len(snap) != 1000 {
		t.Fatalf("expected ring capped at 1000 entries, got %d", len(snap))
	}
	// Verify monotonically increasing Seq values.
	for i := 1; i < len(snap); i++ {
		if snap[i].Seq != snap[i-1].Seq+1 {
			t.Fatalf("non-contiguous seq at %d: %d -> %d", i, snap[i-1].Seq, snap[i].Seq)
		}
	}
}

func BenchmarkBroadcasterPublishScoped300(b *testing.B) {
	bc := NewBroadcaster()
	_, unsub := bc.SubscribeIntent("task-1", 42)
	defer unsub()

	nid99 := int64(99)
	act := pgdb.Activity{ID: 1, NodeID: &nid99, Kind: "tool_call", Detail: "payload"}
	b.SetParallelism(300)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			bc.Publish("task-1", act)
		}
	})
}

func BenchmarkShortTTLCacheHit300(b *testing.B) {
	cache := newShortTTLCache()
	_, _ = cache.GetOrDo("tasks", time.Minute, func() (any, error) { return "cached", nil })
	b.SetParallelism(300)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = cache.GetOrDo("tasks", time.Minute, func() (any, error) { return "miss", nil })
		}
	})
}
