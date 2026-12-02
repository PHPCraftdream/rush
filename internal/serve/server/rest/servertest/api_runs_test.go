package servertest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

func TestAPIRunRegistryTransitions(t *testing.T) {
	states := []api.APIRunState{api.APIRunQueued, api.APIRunRunning, api.APIRunSucceeded, api.APIRunFailed, api.APIRunCancelled, api.APIRunAwaitingAnswer}
	cases := []struct {
		from, to api.APIRunState
		legal    bool
	}{
		{api.APIRunQueued, api.APIRunQueued, false},
		{api.APIRunQueued, api.APIRunRunning, true},
		{api.APIRunQueued, api.APIRunSucceeded, false},
		{api.APIRunQueued, api.APIRunFailed, true},
		{api.APIRunQueued, api.APIRunCancelled, true},
		{api.APIRunQueued, api.APIRunAwaitingAnswer, false},
		{api.APIRunRunning, api.APIRunQueued, false},
		{api.APIRunRunning, api.APIRunRunning, false},
		{api.APIRunRunning, api.APIRunSucceeded, true},
		{api.APIRunRunning, api.APIRunFailed, true},
		{api.APIRunRunning, api.APIRunCancelled, true},
		{api.APIRunRunning, api.APIRunAwaitingAnswer, true},
		{api.APIRunSucceeded, api.APIRunQueued, false},
		{api.APIRunSucceeded, api.APIRunRunning, false},
		{api.APIRunSucceeded, api.APIRunSucceeded, false},
		{api.APIRunSucceeded, api.APIRunFailed, false},
		{api.APIRunSucceeded, api.APIRunCancelled, false},
		{api.APIRunSucceeded, api.APIRunAwaitingAnswer, false},
		{api.APIRunFailed, api.APIRunQueued, false},
		{api.APIRunFailed, api.APIRunRunning, false},
		{api.APIRunFailed, api.APIRunSucceeded, false},
		{api.APIRunFailed, api.APIRunFailed, false},
		{api.APIRunFailed, api.APIRunCancelled, false},
		{api.APIRunFailed, api.APIRunAwaitingAnswer, false},
		{api.APIRunCancelled, api.APIRunQueued, false},
		{api.APIRunCancelled, api.APIRunRunning, false},
		{api.APIRunCancelled, api.APIRunSucceeded, false},
		{api.APIRunCancelled, api.APIRunFailed, false},
		{api.APIRunCancelled, api.APIRunCancelled, false},
		{api.APIRunCancelled, api.APIRunAwaitingAnswer, false},
		{api.APIRunAwaitingAnswer, api.APIRunQueued, false},
		{api.APIRunAwaitingAnswer, api.APIRunRunning, true},
		{api.APIRunAwaitingAnswer, api.APIRunSucceeded, false},
		{api.APIRunAwaitingAnswer, api.APIRunFailed, true},
		{api.APIRunAwaitingAnswer, api.APIRunCancelled, true},
		{api.APIRunAwaitingAnswer, api.APIRunAwaitingAnswer, false},
	}
	if len(cases) != len(states)*len(states) {
		t.Fatalf("transition matrix has %d cases", len(cases))
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s_to_%s", tc.from, tc.to), func(t *testing.T) {
			if got := api.ValidAPIRunTransition(tc.from, tc.to); got != tc.legal {
				t.Fatalf("api.ValidAPIRunTransition(%q,%q)=%v want %v", tc.from, tc.to, got, tc.legal)
			}
		})
	}
}

func TestAPIRunRegistryBoundsEvictionAndTTL(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	r := api.NewAPIRunRegistry(func() time.Time { return now })
	for i := 0; i < api.APIRunMaxRetained; i++ {
		run, err := r.Create("s", "t")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Transition(run.ID, api.APIRunFailed, "", "", ""); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Nanosecond)
	}
	oldest := ""
	for id, entry := range r.Runs {
		if oldest == "" || entry.Sequence < r.Runs[oldest].Sequence {
			oldest = id
		}
	}
	added, err := r.Create("s", "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Get(oldest); ok {
		t.Fatal("oldest finished run was not evicted")
	}
	fullRegistry := api.NewAPIRunRegistry(nil)
	for i := 0; i < api.APIRunMaxRetained; i++ {
		if _, err := fullRegistry.Create("active", "t"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fullRegistry.Create("overflow", "t"); !errors.Is(err, api.ErrAPIRunRegistryFull) {
		t.Fatalf("full registry error=%v", err)
	}
	if _, err := r.Transition(added.ID, api.APIRunFailed, "", "", ""); err != nil {
		t.Fatal(err)
	}
	ttlNow := now
	ttlRegistry := api.NewAPIRunRegistry(func() time.Time { return ttlNow })
	ttlRun, err := ttlRegistry.Create("ttl", "token")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ttlRegistry.Transition(ttlRun.ID, api.APIRunFailed, "", "", ""); err != nil {
		t.Fatal(err)
	}
	ttlNow = ttlNow.Add(api.APIRunTTL - time.Nanosecond)
	if _, ok := ttlRegistry.Get(ttlRun.ID); !ok {
		t.Fatal("run expired before TTL")
	}
	ttlNow = ttlNow.Add(time.Nanosecond)
	if _, ok := ttlRegistry.Get(ttlRun.ID); ok {
		t.Fatal("run retained at TTL boundary")
	}
}

func TestAPIRunRegistryOwnershipAndSessionLookups(t *testing.T) {
	r := api.NewAPIRunRegistry(nil)
	first, err := r.Create("session-b", "token-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Create("session-a", "token-b")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := r.GetOwned(first.ID, "token-a"); !ok || got.ID != first.ID {
		t.Fatalf("owner lookup=%+v,%v", got, ok)
	}
	if _, ok := r.GetOwned(first.ID, "token-b"); ok {
		t.Fatal("foreign token owns run")
	}
	if _, ok := r.GetOwned("absent", "token-a"); ok {
		t.Fatal("missing run found")
	}
	if !r.IsSessionActive("session-a") || !r.IsSessionActive("session-b") {
		t.Fatal("queued session not active")
	}
	if got := r.ActiveSessionIDs(); fmt.Sprint(got) != "[session-a session-b]" {
		t.Fatalf("active sessions=%v", got)
	}
	if _, err := r.Transition(first.ID, api.APIRunSucceeded, "", "", ""); err == nil {
		t.Fatal("queued run succeeded directly")
	}
	if _, err := r.Transition(first.ID, api.APIRunCancelled, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if r.IsSessionActive("session-b") {
		t.Fatal("cancelled session remains active")
	}
	if second.TokenID != "token-b" {
		t.Fatal("token ownership was not retained")
	}
}

func TestAPIRunRegistryConcurrentAccess(t *testing.T) {
	r := api.NewAPIRunRegistry(nil)
	const workers = 24
	var wg sync.WaitGroup
	ids := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			run, err := r.Create(fmt.Sprintf("session-%d", i), fmt.Sprintf("token-%d", i))
			if err != nil {
				t.Errorf("Create: %v", err)
				return
			}
			ids <- run.ID
			if _, err := r.Transition(run.ID, api.APIRunRunning, "", "", ""); err != nil {
				t.Errorf("running transition: %v", err)
				return
			}
			if _, ok := r.GetOwned(run.ID, fmt.Sprintf("token-%d", i)); !ok {
				t.Errorf("owned run %s missing", run.ID)
			}
			if _, err := r.Transition(run.ID, api.APIRunSucceeded, "", "", "message"); err != nil {
				t.Errorf("terminal transition: %v", err)
			}
		}(i)
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		if seen[id] {
			t.Fatalf("duplicate ID %s", id)
		}
		seen[id] = true
	}
	if len(seen) != workers {
		t.Fatalf("runs=%d want %d", len(seen), workers)
	}
}
