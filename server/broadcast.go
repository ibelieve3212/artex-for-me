package server

import (
	"sync"

	"github.com/Autumn-27/artex/db"
)

type bcSub struct {
	ch       chan db.Activity
	intentID int64 // 0 means all intents for this task
}

// Broadcaster is a per-task in-process pub/sub for live activity events. The
// engine publishes each appended activity at its single emit point; SSE handlers
// subscribe per task (or scoped to a single intent). Storage (activity table) and
// the live stream come from the same Publish call, so they never diverge.
type Broadcaster struct {
	mu     sync.RWMutex
	subs   map[string]map[*bcSub]struct{}            // task id -> wildcard subscribers (all intents)
	intent map[string]map[int64]map[*bcSub]struct{}  // task id -> intent id -> scoped subscribers
}

func NewBroadcaster() *Broadcaster {
	return &Broadcaster{
		subs:   map[string]map[*bcSub]struct{}{},
		intent: map[string]map[int64]map[*bcSub]struct{}{},
	}
}

// Subscribe returns a buffered channel of activities for a task plus an
// unsubscribe func the caller must invoke (defer) to release it.
func (b *Broadcaster) Subscribe(task string) (<-chan db.Activity, func()) {
	return b.SubscribeIntent(task, 0)
}

// SubscribeIntent subscribes either to all activities for a task (intentID == 0)
// or exclusively to activities whose NodeID equals intentID (O(1) routing so
// scoped subscribers don't receive bursts from 299 other workers).
func (b *Broadcaster) SubscribeIntent(task string, intentID int64) (<-chan db.Activity, func()) {
	sub := &bcSub{ch: make(chan db.Activity, 1024), intentID: intentID}
	b.mu.Lock()
	if intentID == 0 {
		if b.subs[task] == nil {
			b.subs[task] = map[*bcSub]struct{}{}
		}
		b.subs[task][sub] = struct{}{}
	} else {
		if b.intent[task] == nil {
			b.intent[task] = map[int64]map[*bcSub]struct{}{}
		}
		if b.intent[task][intentID] == nil {
			b.intent[task][intentID] = map[*bcSub]struct{}{}
		}
		b.intent[task][intentID][sub] = struct{}{}
	}
	b.mu.Unlock()

	var once sync.Once
	return sub.ch, func() {
		once.Do(func() {
			b.mu.Lock()
			if intentID == 0 {
				if m := b.subs[task]; m != nil {
					delete(m, sub)
					if len(m) == 0 {
						delete(b.subs, task)
					}
				}
			} else if tm := b.intent[task]; tm != nil {
				if im := tm[intentID]; im != nil {
					delete(im, sub)
					if len(im) == 0 {
						delete(tm, intentID)
					}
				}
				if len(tm) == 0 {
					delete(b.intent, task)
				}
			}
			b.mu.Unlock()
			close(sub.ch)
		})
	}
}

// Publish fans an activity out to all matching subscribers of a task.
// Non-blocking: if a subscriber's buffer is full the event is dropped — the
// client reconnects with its last seq cursor and catches up the gap from the DB,
// so liveness never stalls the engine.
//
// Detail blobs are stripped before fan-out (matching ActivityList / ActivityPage)
// so 300 concurrent workers producing multi-KB tool outputs don't amplify RAM or
// saturate SSE JSON marshaling; the UI lazy-loads detail via /api/activity/{seq}.
func (b *Broadcaster) Publish(task string, a db.Activity) {
	b.mu.RLock()
	wild := b.subs[task]
	var scoped map[*bcSub]struct{}
	if a.NodeID != nil {
		if tm := b.intent[task]; tm != nil {
			scoped = tm[*a.NodeID]
		}
	}
	if len(wild) == 0 && len(scoped) == 0 {
		b.mu.RUnlock()
		return
	}
	a.Detail = ""
	for sub := range wild {
		select {
		case sub.ch <- a:
		default:
		}
	}
	for sub := range scoped {
		select {
		case sub.ch <- a:
		default:
		}
	}
	b.mu.RUnlock()
}
