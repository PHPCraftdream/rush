// Focused unit tests of the invocation-local ps-bounded command journal.
package clijournal

import (
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/diag/audit"
	"github.com/stretchr/testify/require"
)

// TestPSJournalOrderedRecordsAndDisableOnReturn drives the real routing
// (journalWrite → run worker → close-once finish) with a per-run injected
// writer and asserts the actual ordered records.
func TestPSJournalOrderedRecordsAndDisableOnReturn(t *testing.T) {
	ResetCommandJournalForTests()
	defer ResetCommandJournalForTests()
	require.Nil(t, psJournalRun.Load())

	var mu sync.Mutex
	var got []audit.Event
	record := func(ev audit.Event) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, ev)
	}

	beginPSJournal(record)
	journalWrite(audit.Event{"kind": "command_start", "cmd": "rush ps"})
	journalWrite(audit.Event{"kind": "command_end", "cmd": "rush ps", "exit": 0})

	require.True(t, FinishPSJournal(2*time.Second))
	require.Nil(t, psJournalRun.Load(), "run must be disabled on return")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, got, 2)
	require.Equal(t, "command_start", got[0]["kind"])
	require.Equal(t, "command_end", got[1]["kind"])
}

// TestFinishPSJournalBudgetWithGatedWorker proves the sub-second budget:
// with the per-run writer gated forever, a zero-budget finish times out
// (bounded, never blocks), disables the run, and stays safe for later
// sends. The watchdog channel only fires if a mutant makes the finish
// block past its budget.
func TestFinishPSJournalBudgetWithGatedWorker(t *testing.T) {
	ResetCommandJournalForTests()
	defer ResetCommandJournalForTests()

	gate := make(chan struct{})
	defer close(gate)
	blocked := func(audit.Event) { <-gate }

	beginPSJournal(blocked)
	journalWrite(audit.Event{"kind": "command_start", "cmd": "rush ps"})

	result := make(chan bool, 1)
	go func() { result <- FinishPSJournal(0) }()
	select {
	case drained := <-result:
		require.False(t, drained, "a gated worker must time out, not drain")
	case <-time.After(5 * time.Second):
		t.Fatal("FinishPSJournal blocked beyond its budget with a gated worker")
	}
	require.Nil(t, psJournalRun.Load(), "run must be disabled even on timeout")
}

// TestFinishPSJournalWithoutRun proves FinishPSJournal is a safe no-op
// when no ps run was begun; Execute can call it unconditionally.
func TestFinishPSJournalWithoutRun(t *testing.T) {
	ResetCommandJournalForTests()
	defer ResetCommandJournalForTests()
	require.Nil(t, psJournalRun.Load())
	require.True(t, FinishPSJournal(0))
	require.Nil(t, psJournalRun.Load())
}
