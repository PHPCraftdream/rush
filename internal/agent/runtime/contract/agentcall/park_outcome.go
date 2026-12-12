package agentcall

import (
	"context"
	"errors"
	"sync"
)

type (
	ParkOutcome struct {
		Depth    int
		Sequence uint64
	}
	AskStep struct {
		Calls int
		Alone bool
	}
	askStepContextKey int
	AskStepRegistry   struct {
		mu              sync.Mutex
		calls           int
		onlyAskQuestion bool
	}
)

func (ParkOutcome) Error() string { return "agent call parked" }

var ErrParkStepNotAlone = errors.New("park step is not alone")

const stepKey, registryKey askStepContextKey = iota, iota + 1

func put(c context.Context, k, v any) context.Context { return context.WithValue(c, k, v) }
func get(c context.Context, k any) any                { return c.Value(k) }

func WithAskStep(c context.Context, s AskStep) context.Context { return put(c, stepKey, s) }

func AskStepFrom(c context.Context) (AskStep, bool) { v, ok := get(c, stepKey).(AskStep); return v, ok }

func WithAskStepRegistry(c context.Context, r *AskStepRegistry) context.Context {
	return put(c, registryKey, r)
}

func AskStepRegistryFrom(c context.Context) (*AskStepRegistry, bool) {
	v, ok := get(c, registryKey).(*AskStepRegistry)
	return v, ok
}

func (r *AskStepRegistry) lock() func() { r.mu.Lock(); return r.mu.Unlock }
func (r *AskStepRegistry) Reset()       { defer r.lock()(); r.calls, r.onlyAskQuestion = 0, false }
func (r *AskStepRegistry) RecordTool(n string) {
	defer r.lock()()
	r.onlyAskQuestion, r.calls = r.calls == 0 && n == "ask_question", r.calls+1
}

func (r *AskStepRegistry) Snapshot() AskStep {
	defer r.lock()()
	return AskStep{Calls: r.calls, Alone: r.calls == 1 && r.onlyAskQuestion}
}
