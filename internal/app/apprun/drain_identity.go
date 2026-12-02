package apprun

import (
	"sync"

	"github.com/PHPCraftdream/rush/internal/agent"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
)

// Durable-drain assistant identity reconciliation helpers, split out of
// app_run_reviewer.go (2026-09-23, file-size ratchet) as a pure move -- no
// behavior change, same package.
type DrainCompletion struct {
	Result              runq.DrainResult
	Err                 error
	Recorder            *agent.CallResultRecorder
	OriginalOwner       *agent.CallResultRecorder
	AssistantIDs        map[string]struct{}
	TerminalAssistantID string
}

func CloneAssistantIDSet(ids map[string]struct{}) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	clone := make(map[string]struct{}, len(ids))
	for id := range ids {
		clone[id] = struct{}{}
	}
	return clone
}

func RecordDrainAssistantIDs(
	mu *sync.Mutex,
	recorder *agent.CallResultRecorder,
	confirmed map[string]struct{},
	baseline map[string]struct{},
	ids map[string]struct{},
	terminalID string,
) string {
	mu.Lock()
	defer mu.Unlock()
	for id := range ids {
		if id == "" {
			continue
		}
		if _, existed := baseline[id]; existed {
			continue
		}
		confirmed[id] = struct{}{}
		recorder.RecordConfirmed(id)
	}
	if terminalID == "" {
		return ""
	}
	if _, exists := ids[terminalID]; !exists {
		return ""
	}
	if _, existed := baseline[terminalID]; existed {
		return ""
	}
	if _, confirmedTerminal := confirmed[terminalID]; !confirmedTerminal {
		return ""
	}
	recorder.RecordConfirmed(terminalID)
	return terminalID
}
