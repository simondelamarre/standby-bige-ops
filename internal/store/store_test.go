package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// The wake history survives the guardian container: it is in the state file,
// bounded so that a stack woken in a loop cannot grow it without end.
func TestTheWakeHistoryIsSavedAndBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 12, 8, 49, 2, 0, time.UTC)
	for i := 0; i < keepWakes+3; i++ {
		s.AddWake(Wake{At: at.Add(time.Duration(i) * time.Minute), Reason: "visit", UserAgent: fmt.Sprint("agent-", i)})
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	back, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Wakes) != keepWakes {
		t.Fatalf("%d wakes kept, want %d", len(back.Wakes), keepWakes)
	}
	if first, last := back.Wakes[0], back.Wakes[keepWakes-1]; first.UserAgent != "agent-3" || last.UserAgent != fmt.Sprint("agent-", keepWakes+2) || !last.At.Equal(at.Add(time.Duration(keepWakes+2)*time.Minute)) {
		t.Fatalf("kept %+v … %+v", first, last)
	}
}
