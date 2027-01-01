package apictl

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
)

func TestRejectAPITokenArguments(t *testing.T) {
	const token = "rush_01234567.0123456789012345678901234567890123456789012"
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "positional", args: []string{token}},
		{name: "flag value", args: []string{"--remote", token}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := cmdkit.DeepFreshCmd(apiCmd)
			var positional []string
			if tc.name == "flag value" {
				if err := cmd.ParseFlags(tc.args); err != nil {
					t.Fatal(err)
				}
			} else {
				positional = tc.args
			}
			err := cmd.Args(cmd, positional)
			if err == nil {
				t.Fatal("token-looking value accepted")
			}
			var coded *cliout.ExitCodeError
			if !errors.As(err, &coded) || coded.Code() != 2 {
				t.Fatalf("error = %v, want exit code 2", err)
			}
			if got := err.Error(); strings.Contains(got, token) {
				t.Fatalf("error leaked token: %q", got)
			}
		})
	}
}

// Breaking change: moving page-limit validation after APIWithClient sends invalid limits to the remote.
func TestAPIListLimitValidationPrecedesRequests(t *testing.T) {
	var calls atomic.Int32
	queries := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		queries <- r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[],"next_after":null}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", dir)
	t.Setenv("RUSH_GLOBAL_CONFIG", dir)
	t.Setenv("RUSH_GLOBAL_DATA", dir)
	t.Setenv("RUSH_FAULT_TOKEN", "rush_01234567.0123456789012345678901234567890123456789012")
	if err := config.SetAPIRemote("fault", config.APIRemote{URL: server.URL, TokenEnv: "RUSH_FAULT_TOKEN"}, false); err != nil {
		t.Fatal(err)
	}
	if err := config.SetDefaultAPIRemote("fault"); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"sessions", "list", "--limit", "0"},
		{"sessions", "list", "--limit", "201"},
		{"messages", "s1", "--limit", "0"},
		{"messages", "s1", "--limit", "201"},
	} {
		cmd := newAPICmd()
		cmd.SetArgs(args)
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		err := cmd.ExecuteContext(context.Background())
		var coded *cliout.ExitCodeError
		if !errors.As(err, &coded) || coded.Code() != 2 || !strings.Contains(strings.Join(strings.Fields(err.Error()), " "), "--limit must be between 1 and 200") {
			t.Fatalf("args=%v error=%v", args, err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("invalid limits made %d requests", got)
	}

	for _, args := range [][]string{
		{"sessions", "list", "--limit", "1"},
		{"sessions", "list", "--limit", "200"},
		{"messages", "s1", "--limit", "1"},
		{"messages", "s1", "--limit", "200"},
	} {
		cmd := newAPICmd()
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("valid limit args=%v: %v", args, err)
		}
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("valid limits request count=%d, want 4", got)
	}
	for _, want := range []string{"limit=1", "limit=200", "limit=1", "limit=200"} {
		if got := <-queries; got != want {
			t.Fatalf("query=%q, want %q", got, want)
		}
	}
}

func TestAPIRemoteArgumentValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{name: "missing token source", args: []string{"remote", "add", "prod", "--url", "https://example.test"}, want: 2},
		{name: "multiple token sources", args: []string{"remote", "add", "prod", "--url", "https://example.test", "--token-env", "TOKEN", "--token-file", "secret"}, want: 2},
		{name: "missing URL", args: []string{"remote", "add", "prod", "--token-env", "TOKEN"}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newAPICmd()
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err == nil {
				t.Fatal("invalid invocation accepted")
			} else {
				var coded *cliout.ExitCodeError
				if !errors.As(err, &coded) || coded.Code() != tc.want {
					t.Fatalf("error = %v, want code %d", err, tc.want)
				}
			}
		})
	}
}
