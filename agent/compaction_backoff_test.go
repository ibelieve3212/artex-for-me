package agent

import (
	"testing"
	"time"
)

func TestCompactorFailureBackoff(t *testing.T) {
	c := NewCompactor(nil, "test")
	c.cooldown = 10 * time.Millisecond
	c.maxBackoff = 100 * time.Millisecond

	const expID = 89

	if !c.tryStart(expID) {
		t.Fatal("first tryStart should succeed")
	}
	c.finishWithResult(expID, 0, 2)

	// Immediately blocked by exponential backoff (20ms > 10ms cooldown).
	if c.tryStart(expID) {
		t.Fatal("tryStart should be blocked right after failed compaction")
	}

	c.mu.Lock()
	streak := c.failStreak[expID]
	until := time.Until(c.nextAllowed[expID])
	c.mu.Unlock()
	if streak != 1 || until <= 0 {
		t.Fatalf("expected failStreak=1 and positive backoff, got streak=%d until=%v", streak, until)
	}

	// Simulate success -> clears streak and backoff.
	c.finishWithResult(expID, 1, 0)
	c.mu.Lock()
	_, hasStreak := c.failStreak[expID]
	_, hasNext := c.nextAllowed[expID]
	c.mu.Unlock()
	if hasStreak || hasNext {
		t.Fatal("expected success to clear failStreak and nextAllowed")
	}
}
