package server

import (
	"context"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// LogLine is one captured backend log entry exposed by the /api/logs endpoints.
type LogLine struct {
	Seq   int64  `json:"seq"`
	DBID  int64  `json:"db_id,omitempty"` // server_logs.id; 0 for pre-persistence entries
	TS    string `json:"ts"`
	Level string `json:"level"` // info | warn | error
	Tag   string `json:"tag"`   // the leading [tag] (pg / planner / activity / …), if any
	Text  string `json:"text"`
}

// dbWriteReq carries a log line to the async DB writer.
type dbWriteReq struct {
	seq int64
	ll  LogLine
}

// logSinkT tees the standard logger into an in-memory ring buffer and fans new
// lines out to SSE subscribers, so the UI can show a live backend log stream.
// It still passes everything through to stderr (the terminal keeps working).
type logSinkT struct {
	mu   sync.Mutex
	ring []LogLine
	cap  int
	seq  int64
	subs map[chan LogLine]struct{}
	out  io.Writer // passthrough (stderr)

	dbOnce sync.Once
	dbCh   chan dbWriteReq // buffered async channel; nil until SetDB is called
}

var logSink = &logSinkT{cap: 3000, subs: map[chan LogLine]struct{}{}, out: os.Stderr}

// StartLogCapture redirects the standard log package through the in-memory sink
// (still writing to stderr). Call once at startup, as early as possible.
func StartLogCapture() { log.SetOutput(logSink) }

// SetDB wires a postgres DB into the sink once (idempotent). It:
//  1. Restores the last 100 log rows from DB into the ring so the /logs page
//     shows history immediately after restart.
//  2. Starts an async goroutine that persists every subsequent log line to DB.
func (s *logSinkT) SetDB(ctx context.Context, pg *db.DB) {
	if pg == nil {
		return
	}
	s.dbOnce.Do(func() {
		ch := make(chan dbWriteReq, 2000)
		s.mu.Lock()
		s.dbCh = ch
		s.mu.Unlock()

		// Restore last 100 rows from DB → prepend to ring as history context.
		if logs, err := pg.RecentLogs(100); err == nil && len(logs) > 0 {
			s.mu.Lock()
			restored := make([]LogLine, 0, len(logs))
			for _, l := range logs {
				s.seq++
				restored = append(restored, LogLine{
					Seq:   s.seq,
					DBID:  l.ID,
					TS:    l.CreatedAt.Format(time.RFC3339),
					Level: l.Level,
					Tag:   l.Tag,
					Text:  l.Text,
				})
			}
			// Prepend history before any in-memory startup logs already in ring.
			s.ring = append(restored, s.ring...)
			if len(s.ring) > s.cap {
				s.ring = s.ring[len(s.ring)-s.cap:]
			}
			s.mu.Unlock()
		}

		// Async batched writer: drains up to 100 log lines (or 100ms window) into
		// one multi-row INSERT on the work pool so heavy logging under 300 workers
		// never floods PostgreSQL or contends with the API connection pool.
		// Uses os.Stderr directly to report errors and avoids recursive log calls.
		go func() {
			const (
				logBatchMax  = 100
				logBatchWait = 100 * time.Millisecond
			)
			writeDB := pg.Work()
			batch := make([]dbWriteReq, 0, logBatchMax)
			entries := make([]db.LogEntry, 0, logBatchMax)
			flush := func() {
				if len(batch) == 0 {
					return
				}
				entries = entries[:0]
				for _, req := range batch {
					entries = append(entries, db.LogEntry{
						Level: req.ll.Level,
						Tag:   req.ll.Tag,
						Text:  req.ll.Text,
					})
				}
				ids, err := writeDB.InsertLogsBatch(entries)
				if err != nil {
					_, _ = os.Stderr.Write([]byte("[logsink] db write: " + err.Error() + "\n"))
					batch = batch[:0]
					return
				}
				if len(ids) == len(batch) {
					// Stamp DBIDs back into the ring in a single lock acquisition
					// using O(1) index calculation from ring[0].Seq (monotonic).
					s.mu.Lock()
					if len(s.ring) > 0 {
						baseSeq := s.ring[0].Seq
						ringLen := len(s.ring)
						for i, req := range batch {
							idx := int(req.seq - baseSeq)
							if idx >= 0 && idx < ringLen && s.ring[idx].Seq == req.seq {
								s.ring[idx].DBID = ids[i]
							}
						}
					}
					s.mu.Unlock()
				}
				batch = batch[:0]
			}
			timer := time.NewTimer(logBatchWait)
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			defer timer.Stop()
			timerArmed := false
			for {
				select {
				case req, ok := <-ch:
					if !ok {
						flush()
						return
					}
					batch = append(batch, req)
					// Greedily drain already-queued lines up to logBatchMax.
					for len(batch) < logBatchMax {
						select {
						case more, ok2 := <-ch:
							if !ok2 {
								flush()
								return
							}
							batch = append(batch, more)
						default:
							goto drained
						}
					}
				drained:
					if len(batch) >= logBatchMax {
						if timerArmed {
							if !timer.Stop() {
								select {
								case <-timer.C:
								default:
								}
							}
							timerArmed = false
						}
						flush()
					} else if !timerArmed {
						timer.Reset(logBatchWait)
						timerArmed = true
					}
				case <-timer.C:
					timerArmed = false
					flush()
				case <-ctx.Done():
					flush()
					return
				}
			}
		}()
	})
}

// Write implements io.Writer for the log package: one call per log.Printf line.
func (s *logSinkT) Write(p []byte) (int, error) {
	_, _ = s.out.Write(p) // keep the terminal output
	line := strings.TrimRight(string(p), "\n")
	if strings.TrimSpace(line) != "" {
		s.add(parseLog(line))
	}
	return len(p), nil
}

func (s *logSinkT) add(l LogLine) {
	s.mu.Lock()
	s.seq++
	l.Seq = s.seq
	s.ring = append(s.ring, l)
	if len(s.ring) > s.cap {
		// Copy down when backing array grows too large to avoid retaining old memory.
		if cap(s.ring) > s.cap*2 {
			next := make([]LogLine, s.cap, s.cap*2)
			copy(next, s.ring[len(s.ring)-s.cap:])
			s.ring = next
		} else {
			s.ring = s.ring[len(s.ring)-s.cap:]
		}
	}
	ch := s.dbCh
	var subs []chan LogLine
	if len(s.subs) > 0 {
		subs = make([]chan LogLine, 0, len(s.subs))
		for sub := range s.subs {
			subs = append(subs, sub)
		}
	}
	s.mu.Unlock()

	// Async DB write (non-blocking; drops if channel is full under extreme load).
	if ch != nil {
		select {
		case ch <- dbWriteReq{seq: l.Seq, ll: l}:
		default:
		}
	}

	for _, sub := range subs {
		select {
		case sub <- l:
		default:
		}
	}
}

// recent returns ring lines with Seq > since (capped to limit), and the latest seq.
func (s *logSinkT) recent(since int64, limit int) (lines []LogLine, cursor int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor = s.seq
	if limit <= 0 || limit > s.cap {
		limit = s.cap
	}
	for _, l := range s.ring {
		if l.Seq > since {
			lines = append(lines, l)
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines, cursor
}

func (s *logSinkT) subscribe() (<-chan LogLine, func()) {
	ch := make(chan LogLine, 256)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.subs, ch)
			s.mu.Unlock()
			close(ch)
		})
	}
}

// parseLog pulls a level + [tag] out of a standard-logger line; the timestamp is
// the capture time (RFC3339).
func parseLog(line string) LogLine {
	msg := line
	// strip the "2006/01/02 15:04:05" LstdFlags prefix if present
	if len(msg) >= 20 && msg[4] == '/' && msg[7] == '/' && msg[10] == ' ' {
		msg = strings.TrimSpace(msg[19:])
	}
	tag := ""
	if strings.HasPrefix(msg, "[") {
		if i := strings.IndexByte(msg, ']'); i > 1 {
			tag = msg[1:i]
		}
	}
	return LogLine{TS: time.Now().Format(time.RFC3339), Level: levelOf(msg), Tag: tag, Text: msg}
}

func levelOf(msg string) string {
	low := strings.ToLower(msg)
	for _, k := range []string{"fatal", "panic", "error", "err:", "失败", "丢弃", "拒绝", "✕", "不可达"} {
		if strings.Contains(low, k) {
			return "error"
		}
	}
	for _, k := range []string{"warn", "disabled", "禁用", "skip", "stopped", "⚠", "重试"} {
		if strings.Contains(low, k) {
			return "warn"
		}
	}
	return "info"
}
