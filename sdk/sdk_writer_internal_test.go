package sdk

import (
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/message"
)

// gatedWriter lets the first underlying write pause while the test checks
// whether a second default writer can enter. It is intentionally not safe
// without the SDK's wrapper; its small state is protected only so the test
// can report the observed entry order.
type gatedWriter struct {
	mu            sync.Mutex
	firstEntered  chan struct{}
	secondEntered chan struct{}
	release       chan struct{}
	first         bool
}

func newGatedWriter() *gatedWriter {
	return &gatedWriter{
		firstEntered:  make(chan struct{}),
		secondEntered: make(chan struct{}),
		release:       make(chan struct{}),
	}
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	first := !w.first
	if first {
		w.first = true
		close(w.firstEntered)
	} else {
		close(w.secondEntered)
	}
	w.mu.Unlock()
	if first {
		<-w.release
	}
	return len(p), nil
}

// TestClientDefaultWritersShareOneSerializationGate verifies that the
// stdout and stderr Options defaults use one Client-level gate. The second
// underlying write must stay out until the first one is released.
func TestClientDefaultWritersShareOneSerializationGate(t *testing.T) {
	underlying := newGatedWriter()
	client := &Client{stdout: underlying, stderr: underlying}

	stdout := client.defaultWriter(client.stdout)
	stderr := client.defaultWriter(client.stderr)
	firstDone := make(chan struct{})
	go func() {
		_, _ = stderr.Write([]byte("stderr"))
		close(firstDone)
	}()
	<-underlying.firstEntered

	secondDone := make(chan struct{})
	go func() {
		_, _ = stdout.Write([]byte("stdout"))
		close(secondDone)
	}()

	select {
	case <-underlying.secondEntered:
		t.Fatal("concurrent Options-level default writes entered the underlying writer")
	case <-time.After(100 * time.Millisecond):
	}

	close(underlying.release)
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("first default write did not complete")
	}
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("second default write did not complete")
	}
}

// TestNormalizeRunOriginReservedContinuation pins the ingress guard on the
// SDK's Run/RunWithCredentials defaulting (task #219): the harness
// continuation marker ("continuation" or any "continuation:<channel>"
// variant) is reserved to the coordinator's retry loop — an SDK caller
// supplying it is normalized to OriginSDK — while explicit ordinary origins
// pass through and unspecified still defaults to OriginSDK.
func TestNormalizeRunOriginReservedContinuation(t *testing.T) {
	for _, tc := range []struct {
		in   message.Origin
		want message.Origin
	}{
		{in: message.OriginUnspecified, want: OriginSDK},
		{in: message.OriginContinuation, want: OriginSDK},
		{in: message.ContinuationOriginFrom(message.OriginWeb), want: OriginSDK},
		{in: message.ContinuationOriginFrom(message.OriginCLI), want: OriginSDK},
		{in: message.OriginWeb, want: message.OriginWeb},
		{in: message.OriginCLI, want: message.OriginCLI},
		{in: message.OriginAPI, want: message.OriginAPI},
	} {
		if got := normalizeRunOrigin(tc.in); got != tc.want {
			t.Errorf("normalizeRunOrigin(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
