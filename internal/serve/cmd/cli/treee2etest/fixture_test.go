package treee2etest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app/apprun"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/run/wtree"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
	"mvdan.cc/sh/v3/syntax"
)

// model answers a prompt "CALL-<name>" with the call registered under name (in
// calls a run_command one) and, once its result arrives, with
// "answered: <result>". A script makes one call per step instead. Once job
// notices are in the history, the answer is "noticed: <their outputs>".
type model struct {
	mu      sync.Mutex
	calls   map[string][]string // name -> program arguments after programArg
	tools   map[string]toolCall
	scripts map[string][]step
	results map[string][]string // name -> tool results of its script, latest
	exe     string
	// hold, when set, gets the user texts of a turn request; true means it
	// blocked the request and no answer is due.
	hold func(users string) bool
	// holdContext is the cancellation-aware gate used by timeout regressions.
	holdContext func(context.Context, string) bool
}

// step makes the next call of a script from the results so far.
type step func(results []string) toolCall

var noticedOutput = regexp.MustCompile(`output-of-[0-9a-z]+`)

type toolCall struct {
	tool  string
	input map[string]any
}

type chatMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"`
	ToolCallID string `json:"tool_call_id"`
}

func (m chatMessage) text() string {
	if s, ok := m.Content.(string); ok {
		return s
	}
	var out strings.Builder
	parts, _ := m.Content.([]any)
	for _, part := range parts {
		if fields, ok := part.(map[string]any); ok {
			text, _ := fields["text"].(string)
			out.WriteString(text)
		}
	}
	return out.String()
}

func (m *model) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var request struct {
		Messages []chatMessage     `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	_ = json.Unmarshal(body, &request)
	w.Header().Set("Content-Type", "text/event-stream")
	name := ""
	for _, message := range request.Messages {
		if _, rest, ok := strings.Cut(message.text(), "CALL-"); ok && message.Role == "user" {
			if fields := strings.Fields(rest); len(fields) > 0 {
				name = strings.Trim(fields[0], `"`)
			}
		}
	}
	m.mu.Lock()
	args, known := m.calls[name]
	call, custom := m.tools[name]
	script, scripted := m.scripts[name]
	m.mu.Unlock()
	if len(request.Tools) > 0 && m.hold != nil {
		var users strings.Builder
		for _, message := range request.Messages {
			if message.Role == "user" {
				users.WriteString(message.text())
			}
		}
		if m.hold(users.String()) {
			return
		}
	}
	if len(request.Tools) > 0 && m.holdContext != nil {
		var users strings.Builder
		for _, message := range request.Messages {
			if message.Role == "user" {
				users.WriteString(message.text())
			}
		}
		if m.holdContext(r.Context(), users.String()) {
			return
		}
	}
	if len(request.Tools) == 0 || !known && !custom && !scripted {
		text(w, "ok")
		return
	}
	var noticed, results []string
	for _, message := range request.Messages {
		if message.Role == "user" && strings.Contains(message.text(), "Async job ") {
			noticed = append(noticed, noticedOutput.FindAllString(message.text(), -1)...)
		}
		if strings.HasPrefix(message.ToolCallID, "call-"+name+"-") {
			results = append(results, message.text())
		}
	}
	// A turn woken by notices keeps the results of the turn that launched.
	if scripted && len(noticed) == 0 {
		m.mu.Lock()
		m.results[name] = results
		m.mu.Unlock()
	}
	if len(noticed) > 0 {
		text(w, "noticed: "+strings.Join(noticed, " "))
		return
	}
	id := "call-" + name
	if scripted {
		if len(results) >= len(script) {
			text(w, "answered: "+results[len(results)-1])
			return
		}
		id = fmt.Sprintf("call-%s-%d", name, len(results))
		call = script[len(results)](results)
		respondCall(w, id, call)
		return
	}
	for _, message := range request.Messages {
		if message.ToolCallID == "call-"+name {
			text(w, "answered: "+message.text())
			return
		}
	}
	if !custom {
		call = toolCall{"run_command", map[string]any{"program": m.exe, "args": append([]string{programArg}, args...)}}
	}
	respondCall(w, id, call)
}

func respondCall(w io.Writer, id string, call toolCall) {
	input, _ := json.Marshal(call.input)
	chunk(w, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
		"index": 0, "id": id, "type": "function",
		"function": map[string]any{"name": call.tool, "arguments": string(input)},
	}}}, nil)
	chunk(w, map[string]any{}, "tool_calls")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func chunk(w io.Writer, delta map[string]any, finish any) {
	raw, _ := json.Marshal(map[string]any{
		"id": "q", "object": "chat.completion.chunk", "created": 1, "model": "chat",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 3, "total_tokens": 14},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
}

func text(w io.Writer, value string) {
	chunk(w, map[string]any{"role": "assistant", "content": value}, nil)
	chunk(w, map[string]any{}, "stop")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

type fixture struct {
	cwd, data string
	env       []string
	model     *model
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	f := &fixture{cwd: filepath.Join(base, "workspace"), model: &model{
		exe: exe, calls: map[string][]string{}, tools: map[string]toolCall{},
		scripts: map[string][]step{}, results: map[string][]string{},
	}}
	f.data = filepath.Join(f.cwd, ".rush")
	require.NoError(t, os.MkdirAll(f.cwd, 0o700))
	server := httptest.NewServer(f.model)
	t.Cleanup(server.Close)
	config := fmt.Sprintf(`{"options":{"disable_default_providers":true,"store":{"layout":"per_tree"}},"permissions":{"allowed_tools":["run_command"]},`+
		`"providers":{"local":{"id":"local","name":"Local","type":"openai-compat","base_url":%q,"api_key":"test-only","discover_models":false,`+
		`"models":[{"id":"chat","name":"chat","context_window":200000,"default_max_tokens":1000},{"id":"probe","name":"probe","context_window":200000,"default_max_tokens":1000}]}},`+
		`"models":{"smart":{"provider":"local","model":"chat"},"fast":{"provider":"local","model":"probe"},"worker":{"provider":"local","model":"probe"}}}`, server.URL)
	require.NoError(t, os.WriteFile(filepath.Join(f.cwd, "rush.json"), []byte(config), 0o600))
	global := filepath.Join(base, "global-config")
	f.env = []string{
		"RUSH_GLOBAL_DIR=", "RUSH_GLOBAL_DATA=" + filepath.Join(base, "global-data"), "RUSH_GLOBAL_CONFIG=" + global,
		"XDG_DATA_HOME=" + filepath.Join(base, "global-data"), "XDG_CONFIG_HOME=" + global,
		"HOME=" + filepath.Join(base, "home"), "USERPROFILE=" + filepath.Join(base, "home"),
		"RUSH_PROVIDER_CACHE_ONLY=1",
	}
	return f
}

func (f *fixture) command(t *testing.T, ctx context.Context, args ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	encoded, err := json.Marshal(args)
	require.NoError(t, err)
	cmd := platform.Command(ctx, f.model.exe, "-test.run=^TestExecuteHelperProcess$")
	cmd.Dir = f.cwd
	// The last value of a repeated variable wins.
	cmd.Env = append(append(os.Environ(), f.env...), helperEnv+"=1", helperArgsEnv+"="+string(encoded))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second
	return cmd, &stdout, &stderr
}

func (f *fixture) rush(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, args...)
	require.NoError(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout, stderr)
	return stdout.String()
}

// setLayout rewrites options.store.layout of the fixture's rush.json. A run
// migrates it to rush.ktav, which would win over the rewrite.
func (f *fixture) setLayout(t *testing.T, from, to string) {
	t.Helper()
	err := os.Remove(filepath.Join(f.cwd, "rush.ktav"))
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	t.Logf("layout %s: rush.ktav existed=%t", to, err == nil)
	path := filepath.Join(f.cwd, "rush.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	old := fmt.Sprintf(`"layout":%q`, from)
	require.Contains(t, string(raw), old)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(raw), old, fmt.Sprintf(`"layout":%q`, to), 1)), 0o600))
}

// runShared runs under the single layout: a new session stays in the shared store.
func (f *fixture) runShared(t *testing.T, session, prompt string) {
	t.Helper()
	f.setLayout(t, "per_tree", "single")
	f.run(t, session, prompt)
	f.setLayout(t, "single", "per_tree")
}

func (f *fixture) run(t *testing.T, session, prompt string) string {
	t.Helper()
	return f.rush(t, "run", "--role", "smart", "--json", "--session", session, "--timeout", "45s", prompt)
}

// inTree runs check on the tree database of the session.
func (f *fixture) inTree(t *testing.T, session string, check func(count func(query string) int)) {
	t.Helper()
	f.treeDB(t, session, func(conn *sql.DB) { check(counter(t, conn)) })
}

func (f *fixture) treeDB(t *testing.T, session string, check func(*sql.DB)) {
	t.Helper()
	ctx := context.Background()
	store, err := treestore.New(ctx, f.data, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	treeID, err := store.Resolve(ctx, session)
	require.NoError(t, err)
	conns, err := store.Open(ctx, treeID)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Release(treeID)) }()
	check(conns.Write)
}

func counter(t *testing.T, conn *sql.DB) func(string) int {
	return func(query string) (n int) {
		t.Helper()
		require.NoError(t, conn.QueryRowContext(context.Background(), query).Scan(&n), query)
		return n
	}
}

// requireNothingShared fails on any batch, message or file row in the shared store:
// the fixtures hold tree sessions only.
func (f *fixture) requireNothingShared(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Connect(ctx, f.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.ReleaseConn(conn)) }()
	count := counter(t, conn)
	require.Zero(t, count(`SELECT COUNT(*) FROM sessions`))
	require.Zero(t, count(`SELECT COUNT(*) FROM messages`))
	require.Zero(t, count(`SELECT COUNT(*) FROM session_notices`))
	require.Zero(t, count(`SELECT COUNT(*) FROM files`))
	require.Zero(t, count(`SELECT COUNT(*) FROM read_files`))
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'batch\_%' ESCAPE '\' AND name != 'batch_runner_checkpoints'`)
	require.NoError(t, err)
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		tables = append(tables, name)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, tables)
	for _, table := range tables {
		require.Zero(t, count(fmt.Sprintf(`SELECT COUNT(*) FROM %q`, table)), table)
	}
}

func resumeWorktreeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	main := filepath.Join(filepath.Dir(f.cwd), "main checkout")
	require.NoError(t, os.Rename(f.cwd, main))
	f.cwd = main
	f.data = filepath.Join(main, ".rush")
	// A new worktree would need its own consent for a project config.
	global := filepath.Join(filepath.Dir(main), "global-config")
	require.NoError(t, os.MkdirAll(global, 0o700))
	require.NoError(t, os.Rename(filepath.Join(main, "rush.json"), filepath.Join(global, "rush.json")))
	gitConfig := filepath.Join(filepath.Dir(main), "isolated-git-config")
	require.NoError(t, os.WriteFile(gitConfig, nil, 0o600))
	f.env = append(f.env,
		"RUSH_PROJECT_STORE=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+gitConfig,
		"GIT_CONFIG_COUNT=0",
		"GIT_DIR=",
		"GIT_WORK_TREE=",
		"GIT_INDEX_FILE=",
		"GIT_COMMON_DIR=",
		"GIT_CEILING_DIRECTORIES=",
	)
	require.NoError(t, os.WriteFile(filepath.Join(main, ".gitignore"), []byte("worktrees/\n.rush/\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(main, "README.md"), []byte("resume fixture\n"), 0o600))
	resumeGit(t, main, "init", "-q")
	resumeGit(t, main, "symbolic-ref", "HEAD", "refs/heads/main")
	resumeGit(t, main, "config", "user.email", "resume-test@example.invalid")
	resumeGit(t, main, "config", "user.name", "resume test")
	resumeGit(t, main, "add", ".gitignore", "README.md")
	resumeGit(t, main, "commit", "-q", "-m", "resume fixture")
	return f
}

func resumeGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	env := make([]string, 0, len(os.Environ())+2)
	for _, item := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(item), "GIT_") {
			env = append(env, item)
		}
	}
	cmd.Env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "empty-gitconfig"))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

func splitPrintedShellCommand(t *testing.T, command string) []string {
	t.Helper()
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "resume hint")
	require.NoError(t, err)
	require.Len(t, file.Stmts, 1)
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	require.True(t, ok)
	args := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		value, literal := printedShellWord(word.Parts)
		require.True(t, literal, "resume command must contain literal shell arguments: %s", command)
		args = append(args, value)
	}
	return args
}

func printedShellWord(parts []syntax.WordPart) (string, bool) {
	var value strings.Builder
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit:
			value.WriteString(part.Value)
		case *syntax.DblQuoted:
			inner, ok := printedShellWord(part.Parts)
			if !ok {
				return "", false
			}
			value.WriteString(inner)
		case *syntax.SglQuoted:
			value.WriteString(part.Value)
		default:
			return "", false
		}
	}
	return value.String(), true
}

// The printed command, taken literally, continues the run from the main checkout.
// Revert-check: return "" from review.ResumePlace, or do not quote in ResumeCommand.
func TestTimeoutResumeHintReplaysWorktreeSessionFromMainCheckout(t *testing.T) {
	for _, tc := range []struct {
		name, slug, session string
		flags, want         []string
	}{
		{"session with spaces", "resume-lane", "session with spaces", nil, []string{"--worktree", "resume-lane"}},
		{"session of the slug", "slug-lane", "slug-lane", nil, []string{"--worktree", "slug-lane"}},
		{"branch and isolated store", "own-lane", "own-lane", []string{"--branch", "feature/own", "--isolated-store"}, []string{"--worktree", "own-lane", "--branch", "feature/own", "--isolated-store"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := append([]string{"rush", "run", "--role", "smart"}, tc.want...)
			runTimeoutResumeScenario(t, tc.slug, tc.session, tc.flags, append(want, "--session", tc.session))
		})
	}
}

func runTimeoutResumeScenario(t *testing.T, slug, session string, flags, want []string) {
	t.Helper()
	f := resumeWorktreeFixture(t)
	requestHeld := make(chan struct{}, 1)
	continuationSeen := make(chan string, 1)
	var held atomic.Bool
	f.model.holdContext = func(ctx context.Context, users string) bool {
		if strings.Contains(users, apprun.ContinueUnfinishedPrompt) {
			select {
			case continuationSeen <- users:
			default:
			}
		}
		if strings.Contains(users, "CALL-cutoff") && held.CompareAndSwap(false, true) {
			requestHeld <- struct{}{}
			<-ctx.Done()
			return true
		}
		return false
	}

	args := []string{"run", "--role", "smart", "--json", "--agents", "agent-allow", "--worktree", slug}
	args = append(args, flags...)
	if session != slug {
		args = append(args, "--session", session)
	}
	args = append(args, "--timeout", "20s", "CALL-cutoff")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, args...)
	require.NoError(t, cmd.Start())
	requestWasHeld := false
	select {
	case <-requestHeld:
		requestWasHeld = true
	case <-ctx.Done():
	}
	waitErr := cmd.Wait()
	require.True(t, requestWasHeld, "provider request was not held before timeout\nstdout: %s\nstderr: %s", stdout, stderr)
	require.Error(t, waitErr, "the interrupted CLI run must exit with its timeout")
	output := strings.Join(strings.Fields(stdout.String()+" "+stderr.String()), " ")
	var initial struct {
		ExitReason    string `json:"exit_reason"`
		SessionID     string `json:"session_id"`
		ResumeCommand string `json:"resume_command"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &initial), stdout.String())
	require.Equal(t, "timeout", initial.ExitReason)
	require.Equal(t, session, initial.SessionID)
	require.NotEmpty(t, initial.ResumeCommand)
	require.Contains(t, output, "timeout")

	argv := splitPrintedShellCommand(t, initial.ResumeCommand)
	require.Equal(t, want, argv)

	resumeCtx, resumeCancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer resumeCancel()
	resumedCmd, resumedOut, resumedErr := f.command(t, resumeCtx, argv[1:]...)
	require.NoError(t, resumedCmd.Run(), "literal printed hint from main checkout failed\nstdout: %s\nstderr: %s", resumedOut, resumedErr)
	require.Contains(t, resumedOut.String(), "ok")
	select {
	case users := <-continuationSeen:
		require.Contains(t, users, apprun.ContinueUnfinishedPrompt)
	default:
		t.Fatal("literal resume did not send the built-in continuation prompt")
	}

	worktree, err := filepath.EvalSymlinks(filepath.Join(f.cwd, "worktrees", slug))
	require.NoError(t, err)
	require.Contains(t, worktree, "main checkout")
	if slices.Contains(flags, "--isolated-store") {
		f.data = wtree.IsolatedWorktreeStorePath(f.cwd, session)
	} else {
		f.data, err = config.ResolveDataDirectory(worktree, "")
		require.NoError(t, err)
	}
	f.treeDB(t, session, func(conn *sql.DB) {
		var root string
		require.NoError(t, conn.QueryRowContext(context.Background(), `SELECT workspace_root FROM sessions WHERE id = ?`, session).Scan(&root))
		require.Equal(t, config.WorkspaceRoot(worktree), root)
	})
	f.inTree(t, session, func(count func(string) int) {
		require.Equal(t, 1, count(`SELECT COUNT(*) FROM messages WHERE role = 'user' AND parts LIKE '%Continue from where you stopped. Do not redo finished work.%'`))
	})
	f.requireNothingShared(t)
	f.data = filepath.Join(f.cwd, ".rush")
}

// Revert-check: restore the bare "no prompt provided".
func TestRunWithoutPromptSaysWhatIsMissing(t *testing.T) {
	f := resumeWorktreeFixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--worktree", "new-lane"}, `this worktree has no session to continue yet. To start new work: rush run --role fast --worktree new-lane "<prompt>"`},
		{[]string{"--worktree", "new-lane", "--session", "no such"}, `session "no such" does not exist yet. To start new work: rush run --role fast --worktree new-lane --session 'no such' "<prompt>"`},
		{nil, `none was named. To start new work: rush run --role fast "<prompt>"`},
	} {
		code, stdout, stderr := f.exit(t, "", append([]string{"run", "--role", "fast"}, tc.args...)...)
		require.NotZero(t, code)
		// The CLI capitalizes an error and wraps it, also at a hyphen.
		bare := func(s string) string { return strings.Join(strings.Fields(s), "") }
		got := bare(stdout + stderr)
		require.Contains(t, got, bare("No prompt provided: "))
		require.Contains(t, got, bare(tc.want))
		require.Contains(t, got, bare("To continue: rush run --role fast --session <session id>, or --worktree <slug>"))
	}
}
