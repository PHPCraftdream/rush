package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestGuardSourceTreeRunRelease(t *testing.T) {
	done := make(chan error, 1)
	go func() {
		done <- guardSourceTreeRun(func() error { return errors.New("boom") }, time.Second)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("guardSourceTreeRun = %v, want released error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog: guard did not release its error")
	}
}

func TestGuardSourceTreeRunWatchdog(t *testing.T) {
	blocked := make(chan struct{})
	defer close(blocked)
	done := make(chan error, 1)
	go func() {
		done <- guardSourceTreeRun(func() error { <-blocked; return nil }, 0)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "fail closed") {
			t.Fatalf("guardSourceTreeRun = %v, want fail-closed denial", err)
		}
	case <-time.After(time.Second):
		t.Fatal("watchdog: denial not returned within budget")
	}
}
