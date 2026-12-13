package remotectl

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
)

func TestAPIRemoteCredentialSourceNeverContainsSecret(t *testing.T) {
	for _, tc := range []struct {
		remote config.APIRemote
		want   string
	}{
		{config.APIRemote{TokenEnv: "RUSH_SECRET"}, "environment:RUSH_SECRET"},
		{config.APIRemote{TokenFile: "/secret/path"}, "file"},
		{config.APIRemote{}, "none"},
	} {
		if got := remoteCredentialSource(tc.remote); got != tc.want {
			t.Errorf("remoteCredentialSource() = %q, want %q", got, tc.want)
		}
	}
	const secret = "rush_01234567.0123456789012345678901234567890123456789012"
	if got := remoteCredentialSource(config.APIRemote{TokenFile: secret}); strings.Contains(got, secret) {
		t.Fatalf("credential source exposed secret %q", got)
	}
}

func TestAPIRemoteTLSFacts(t *testing.T) {
	for _, tc := range []struct{ url, pin, tls, pinFact string }{
		{"https://api.example.test", "", "HTTPS certificate verification enabled (unless --insecure-skip-verify is used)", "not configured"},
		{"http://localhost:8080", "sha256//x", "HTTP cleartext", "configured"},
	} {
		if got := remoteTLSFact(tc.url); got != tc.tls {
			t.Errorf("remoteTLSFact(%q) = %q", tc.url, got)
		}
		if got := pinFact(tc.pin); got != tc.pinFact {
			t.Errorf("pinFact(%q) = %q", tc.pin, got)
		}
	}
}

func TestSortedRemoteNames(t *testing.T) {
	got := sortedRemoteNames(map[string]config.APIRemote{"z": {}, "a": {}, "m": {}})
	if strings.Join(got, ",") != "a,m,z" {
		t.Fatalf("sortedRemoteNames() = %v", got)
	}
}

type fakeAPIEventsIdleTimer struct {
	c      chan time.Time
	resets int
}

func (t *fakeAPIEventsIdleTimer) C() <-chan time.Time { return t.c }
func (t *fakeAPIEventsIdleTimer) Stop() bool          { return true }
func (t *fakeAPIEventsIdleTimer) Reset(time.Duration) bool {
	t.resets++
	if t.resets == 2 {
		t.c <- time.Time{}
	}
	return true
}

func TestAPIEventsReplayCommandExitsIdleAfterReplay(t *testing.T) {
	cmdtest.KtavIsolateGlobalEnv(t)
	var lastEventID atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastEventID.Store(r.Header.Get("Last-Event-ID"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		for _, frame := range []string{"id: 8\nevent: message\ndata: {\"n\":8}\n\n", "id: 9\nevent: message\ndata: {\"n\":9}\n\n"} {
			if _, err := io.WriteString(w, frame); err != nil {
				return
			}
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	configData := datadir.GlobalConfigData()
	if err := os.MkdirAll(filepath.Dir(configData), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	remote := map[string]any{"url": srv.URL, "token_env": "RUSH_API_EVENTS_TEST_TOKEN"}
	data, err := json.Marshal(map[string]any{"api": map[string]any{"remotes": map[string]any{"test": remote}, "default_remote": "test"}})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(configData, data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("RUSH_API_EVENTS_TEST_TOKEN", "rush_01234567.0123456789012345678901234567890123456789012")
	timer := &fakeAPIEventsIdleTimer{c: make(chan time.Time, 1)}
	cmd := newAPIEventsCmd(func(time.Duration) apiEventsIdleTimer {
		return timer
	})
	cmd.Flags().String("remote", "", "")
	cmd.Flags().String("ca", "", "")
	cmd.Flags().String("pin", "", "")
	cmd.Flags().String("client-cert", "", "")
	cmd.Flags().String("client-key", "", "")
	cmd.Flags().Bool("allow-cleartext", false, "")
	cmd.Flags().Bool("insecure-skip-verify", false, "")
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().Bool("quiet", false, "")
	cmd.Flags().Duration("timeout", 0, "")
	var stdout, stderr strings.Builder
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())
	cmd.SetArgs([]string{"s1", "--after", "7", "--remote", "test"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("api events exit: %v stderr=%q", err, stderr.String())
	}
	if got := stdout.String(); got != "{\"n\":8}\n{\"n\":9}\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got, _ := lastEventID.Load().(string); got != "7" {
		t.Fatalf("Last-Event-ID = %q, want 7", got)
	}
	if timer.resets != 2 {
		t.Fatalf("timer resets = %d, want 2", timer.resets)
	}
}
