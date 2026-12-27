// Consent for the commands a project's config files ask Rush to run.

package cfgstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/config/io/cfgcommit"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/config/store/settings"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/kit/text/secretmask"
	"mvdan.cc/sh/v3/syntax"
)

var consentRequired atomic.Bool

// SetProjectConsentRequired turns the consent gate on or off for the process;
// restore puts the previous value back. The rush CLI turns it on.
func SetProjectConsentRequired(required bool) (restore func()) {
	previous := consentRequired.Swap(required)
	return func() { consentRequired.Store(previous) }
}

// ProjectConsentRequired reports whether project commands need consent.
func ProjectConsentRequired() bool { return consentRequired.Load() }

// ProjectCommand is one command a project config file asks for.
type ProjectCommand struct {
	File  string
	Field string
	Text  string
	key   string
}

// consentRecord holds the approved command hashes and the consent epoch by
// project. The epoch is bumped on every locked write; publishers compare it to
// detect a record that changed under them.
type consentRecord struct {
	Projects map[string][]string `json:"projects"`
	Epochs   map[string]uint64   `json:"epochs,omitempty"`
}

func consentFile() string {
	return filepath.Join(filepath.Dir(datadir.GlobalConfigData()), "project-consent.json")
}

// consentProject identifies a project; linked worktrees share the main one.
func consentProject(workingDir string) string {
	root := datadir.ProjectBoundary(datadir.CanonicalConfigPath(workingDir))
	if info := datadir.LinkedWorktreeInfo(root); info != nil {
		if main := datadir.LinkedWorktreeMainRoot(info); main != "" {
			root = main
		}
	}
	return foldConfigPath(root)
}

func commandHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// consentArtefact is what a publisher reads to gate an operation: the consent
// record path, the canonical project, its epoch and its approved hashes.
type consentArtefact struct {
	path    string
	project string
	epoch   uint64
	grants  map[string]struct{}
}

// ErrConsentEpochChanged reports that the consent record changed between a
// read and a publish attempt, so the operation must be re-consented.
var ErrConsentEpochChanged = errors.New("project consent record changed, review and allow the commands again")

func readConsentRecord(path string) (consentRecord, error) {
	record := consentRecord{}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	err = json.Unmarshal(data, &record)
	return record, err
}

// readConsentArtefactAt reads the consent record and returns the artefact for
// project: the record's approved hashes for that single project.
func readConsentArtefactAt(path, project string) (*consentArtefact, error) {
	record, err := readConsentRecord(path)
	if err != nil {
		return nil, err
	}
	grants := map[string]struct{}{}
	for _, hash := range record.Projects[project] {
		grants[hash] = struct{}{}
	}
	return &consentArtefact{
		path:    path,
		project: project,
		epoch:   record.Epochs[project],
		grants:  grants,
	}, nil
}

// readConsentArtefact reads the consent record and returns the artefact for
// the working directory's canonical project.
func readConsentArtefact(workingDir string) (*consentArtefact, error) {
	return readConsentArtefactAt(consentFile(), consentProject(workingDir))
}

// publish runs fn only if the consent record still matches this artefact: the
// same bounded lock as the writer, held through fn, then an epoch and grants
// comparison. It returns ErrConsentEpochChanged on lock or read failure or on
// a mismatch. A nil artefact just calls fn.
func (a *consentArtefact) publish(ctx context.Context, fn func() error) error {
	if a == nil {
		return fn()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, a.path+".lock")
	if err != nil {
		return fmt.Errorf("lock the project consent record: %w: %w", err, ErrConsentEpochChanged)
	}
	defer func() { _ = lock.Release() }()
	current, err := readConsentArtefactAt(a.path, a.project)
	if err != nil {
		return fmt.Errorf("read %s: %w: %w", a.path, err, ErrConsentEpochChanged)
	}
	if current.epoch != a.epoch || !maps.Equal(current.grants, a.grants) {
		return ErrConsentEpochChanged
	}
	return fn()
}

// consentAdmitTestHook, when set, runs at the top of every expansion-time
// admission decision (the screen's admission closure, immediately before the
// artefact comparison — OUTSIDE the removable check), so removing the
// comparison still leaves the barrier firing while the sentinel expands.
// Test seam only; production callers never set it.
var consentAdmitTestHook func()

// admit re-admits the captured artefact against the live record: the same
// bounded cross-process lock and epoch+grants comparison as publish, with a
// no-op callback, so an admission is serialized against the revoker exactly
// like a commit. It never merges a stale artefact with a current epoch and
// never re-stamps: any difference, and every lock or read failure, denies.
func (a *consentArtefact) admit(ctx context.Context) error {
	if a == nil {
		return fmt.Errorf("no project consent record: %w", ErrConsentEpochChanged)
	}
	return a.publish(ctx, func() error { return nil })
}

// AuthorizeMCPLaunch implements cfgmodel.MCPLaunchAdmission for the captured
// artefact: one bounded live-record admission per MCP launch, serialized
// against the revoker under the same file lock as every grant and revoke.
// It compares the captured epoch and grant set as a whole — never
// per-command — so a stale artefact is denied outright instead of being
// merged with the current record, and no lock or read failure ever grants.
// A nil artefact (a strict store whose record could not be captured) denies.
func (a *consentArtefact) AuthorizeMCPLaunch(ctx context.Context) error {
	return a.admit(ctx)
}

// LaunchAdmission returns the artefact a strict screen captured, as the
// launch admission to pin onto project-derived MCP definitions. A nil or
// non-strict screen gates nothing (consent is not required); a strict screen
// whose capture failed returns a typed-nil artefact whose
// AuthorizeMCPLaunch denies, so the candidate never publishes an ungated
// project definition.
func (s *ConsentScreen) LaunchAdmission() cfgmodel.MCPLaunchAdmission {
	if s == nil || !s.strict {
		return nil
	}
	return s.artefact
}

// approvedCommands fails closed: an unreadable record approves nothing.
func approvedCommands(workingDir string) map[string]struct{} {
	approved := map[string]struct{}{}
	artefact, err := readConsentArtefact(workingDir)
	if err != nil {
		slog.Warn("Cannot read the project consent record", "path", consentFile(), "error", err)
		return approved
	}
	for hash := range artefact.grants {
		approved[hash] = struct{}{}
	}
	return approved
}

// CheckGrantAllowed applies the settings lock to granting consent. locked
// reports that a lock is set.
func CheckGrantAllowed(workingDir, workspacePath string) (locked bool, err error) {
	locked, err = settings.CheckGrantPassword(workspacePath, workingDir)
	if err != nil {
		err = fmt.Errorf("allowing project commands needs the settings password, pass it with --password <password>: %w", err)
	}
	return locked, err
}

// updateConsentRecord rewrites the consent record under its lock, unless
// change reports false. project is the canonical project whose epoch is bumped
// once per write, with overflow protection, inside the same locked write. It
// is the only writer of the record; an unreadable one is left as it is.
func updateConsentRecord(project string, change func(*consentRecord) (bool, error)) error {
	path := consentFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, path+".lock")
	if err != nil {
		return fmt.Errorf("lock the project consent record: %w", err)
	}
	defer func() { _ = lock.Release() }()

	record, err := readConsentRecord(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if write, err := change(&record); err != nil || !write {
		return err
	}
	next := record.Epochs[project] + 1
	if next == 0 {
		return fmt.Errorf("consent epoch for project %s overflowed, refusing to write %s", project, path)
	}
	if record.Epochs == nil {
		record.Epochs = map[string]uint64{}
	}
	record.Epochs[project] = next
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return cfgcommit.AtomicWriteFile(path, data, 0o600)
}

// approveCommands adds keys to the project's approved set.
func approveCommands(workingDir, workspacePath string, keys []string) error {
	if _, err := CheckGrantAllowed(workingDir, workspacePath); err != nil {
		return err
	}
	project := consentProject(workingDir)
	return updateConsentRecord(project, func(record *consentRecord) (bool, error) {
		addApprovals(record, project, keys)
		return true, nil
	})
}

// RevokeProjectCommands drops the project's approvals and returns how many
// there were. Under a settings lock it needs the password, like granting, and
// it bumps the project's epoch even when nothing was approved.
func RevokeProjectCommands(workingDir, workspacePath string) (removed int, err error) {
	project := consentProject(workingDir)
	err = updateConsentRecord(project, func(record *consentRecord) (bool, error) {
		if _, err := settings.CheckGrantPassword(workspacePath, workingDir); err != nil {
			return false, fmt.Errorf("revoking consent needs the settings password, pass it with --password <password>: %w", err)
		}
		removed = len(record.Projects[project])
		delete(record.Projects, project)
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

func addApprovals(record *consentRecord, project string, keys []string) {
	if record.Projects == nil {
		record.Projects = map[string][]string{}
	}
	hashes := record.Projects[project]
	for _, key := range keys {
		hashes = append(hashes, commandHash(key))
	}
	slices.Sort(hashes)
	record.Projects[project] = slices.Compact(hashes)
}

// ConsentScreen removes unapproved commands from project documents. strict
// marks a screen that captured a consent artefact (startup screening and
// strict reload holds); non-strict reload screens never gate expansions.
type ConsentScreen struct {
	hold       *substitutionHold
	artefact   *consentArtefact
	captureErr error
	strict     bool
}

// NewConsentScreen returns nil when consent is not required.
func NewConsentScreen(workingDir string) *ConsentScreen {
	if !ProjectConsentRequired() {
		return nil
	}
	// Capture the artefact once; on read failure approve nothing but keep
	// screening.
	artefact, captureErr := readConsentArtefact(workingDir)
	if captureErr != nil {
		slog.Warn("Cannot read the project consent record", "path", consentFile(), "error", captureErr)
	}
	approved := map[string]struct{}{}
	if artefact != nil {
		for hash := range artefact.grants {
			approved[hash] = struct{}{}
		}
	}
	store := &ConfigStore{
		workingDir: workingDir,
		strict:     true,
		approved:   approved,
		// Non-nil: the hold screens only stores that have a trust set.
		substAllowed: map[string]struct{}{},
	}
	hold := store.newSubstitutionHold(nil)
	hold.seen = map[string]bool{}
	return &ConsentScreen{hold: hold, artefact: artefact, captureErr: captureErr, strict: true}
}

// Documents returns docs without the unapproved commands; nil-safe.
func (c *ConsentScreen) Documents(docs []docread.StableConfigDocument) []docread.StableConfigDocument {
	if c == nil {
		return docs
	}
	return c.hold.documents(docs)
}

// Tolerates reports whether err from provider setup is the gate's doing; nil-safe.
func (c *ConsentScreen) Tolerates(err error) bool {
	return c != nil && c.hold.toleratesNoProviders(err)
}

// Document screens one document; nil-safe.
func (c *ConsentScreen) Document(path string, data []byte) []byte {
	if c == nil {
		return data
	}
	return c.hold.document(path, data)
}

// AdmissionCheck returns the field-origin-aware expansion admission gate.
// projectScoped carries the provider-level tags (provider ids with project
// provenance, "" for project-tier options.network); projectFields carries
// the per-provider FIELD tags (api_key/base_url/header.<k>) — a mixed id's
// field that its project documents do not name is a global-inherited value
// and stays exempt; only discover/composed values ("discovery") keep the
// provider-level wildcard. Unscoped resolutions and global-only providers
// are always exempt, whatever the consent epoch does. Gated scopes re-read
// the consent record fresh under its file lock on every call and deny on any
// difference, lock or read failure (fail closed), including a failed
// capture; there is no zero-grant shortcut. Nil when the screen is nil or
// non-strict. nil-safe.
func (c *ConsentScreen) AdmissionCheck(projectScoped map[string]bool, projectFields map[string]map[string]bool) envresolve.AdmissionCheck {
	if c == nil || !c.strict {
		return nil
	}
	return func(ctx context.Context, scope envresolve.FieldScope) error {
		if scope.Provider == "" {
			if !projectScoped[""] {
				return nil
			}
		} else {
			if !projectScoped[scope.Provider] {
				return nil
			}
			if set := projectFields[scope.Provider]; len(set) > 0 && !set[scope.Field] && scope.Field != "discovery" {
				return nil
			}
		}
		if c.artefact == nil {
			if c.captureErr != nil {
				return fmt.Errorf("read the project consent record: %w: %w", c.captureErr, ErrConsentEpochChanged)
			}
			return fmt.Errorf("no project consent record: %w", ErrConsentEpochChanged)
		}
		// Test seam: fires BEFORE the removable artefact comparison inside
		// admit, so the A.4 oracle mutation (admit's publish call → nil)
		// still barriers here and the zero-sentinel assertion then fails on
		// the expansion itself.
		if consentAdmitTestHook != nil {
			consentAdmitTestHook()
		}
		return c.artefact.admit(ctx)
	}
}

// ConsentResolverOption returns the shell-resolver option that installs the
// screen's field-scoped admission check. The option travels through
// RebaseShellResolverEnv (RUSH_ overlays) together with the expander and the
// bound context; the per-field views (WithFieldScope) are rebuilt from the
// rebased base at each call site, so a rebased resolver is never unguarded.
// A nil or non-strict screen yields a no-op option.
func ConsentResolverOption(screen *ConsentScreen, projectScoped map[string]bool, projectFields map[string]map[string]bool) envresolve.ShellResolverOption {
	return envresolve.WithAdmissionCheck(screen.AdmissionCheck(projectScoped, projectFields))
}

// ProviderAdmission returns the pinned per-provider use-time admission gate
// of the captured artefact, tagged terminal for tolerant callers via
// envresolve.ErrAdmissionDenied. providerID may be "": the request worker
// consumes that form for project-tier options.network. The concrete denial is
// the consent error (ErrConsentEpochChanged / ProjectConsentError family) —
// never a bare string comparison of resolver output, and never re-stamped
// against the current snapshot. Nil when there is nothing to gate: a nil or
// non-strict screen, or no captured artefact. nil-safe.
func (c *ConsentScreen) ProviderAdmission() func(ctx context.Context, providerID string) error {
	if c == nil || !c.strict {
		return nil
	}
	return func(ctx context.Context, providerID string) error {
		if err := c.artefact.admit(ctx); err != nil {
			return fmt.Errorf("%w: provider %s: %w", envresolve.ErrAdmissionDenied, providerID, err)
		}
		return nil
	}
}

// HookAdmission returns the pinned use-time admission gate of the captured
// artefact for PreToolUse hook commands — the gate hooks.Runner re-checks at
// the actual firing (plan A.2-5 hooks). Every call re-reads the consent
// record fresh under its file lock and compares epoch AND grants to the
// captured artefact, independent of config reload; any difference and every
// lock or read failure denies (fail closed). Nil when there is nothing to
// gate: a nil or non-strict screen or no captured artefact — a project hook
// could not have survived screening without one. nil-safe.
func (c *ConsentScreen) HookAdmission() func(ctx context.Context) error {
	if c == nil || !c.strict || c.artefact == nil {
		return nil
	}
	return c.artefact.admit
}

// PendingProjectCommands lists the commands in docs that have no consent.
func PendingProjectCommands(workingDir string, docs []docread.StableConfigDocument) []ProjectCommand {
	approved := approvedCommands(workingDir)
	store := &ConfigStore{workingDir: workingDir}
	seen := map[string]bool{}
	var pending []ProjectCommand
	for _, document := range docs {
		if !document.Present || store.globalConfigFile(document.Path) {
			continue
		}
		doc, ok := decodeDocument(document.Data)
		if !ok {
			continue
		}
		walkCommands(nil, doc, true, func(path []string, key string, value any) {
			if _, ok := approved[commandHash(key)]; ok || seen[key] {
				return
			}
			seen[key] = true
			text := describeCommand(value)
			if raw, ok := value.(string); ok && len(path) > 2 && isServerEntry(path[:2]) {
				text = consentValue(raw)
			}
			pending = append(pending, ProjectCommand{
				File:  document.Path,
				Field: printable(strings.Join(path, ".")),
				Text:  printable(text),
				key:   key,
			})
		})
	}
	slices.SortStableFunc(pending, func(a, b ProjectCommand) int {
		return strings.Compare(a.File+"\x00"+a.Field, b.File+"\x00"+b.Field)
	})
	return pending
}

// ApproveProjectCommands records the operator's consent for commands.
func ApproveProjectCommands(workingDir, workspacePath string, commands []ProjectCommand) error {
	keys := make([]string, len(commands))
	for i, command := range commands {
		keys[i] = command.key
	}
	return approveCommands(workingDir, workspacePath, keys)
}

// ProjectConsentError refuses work that needs unapproved project commands.
type ProjectConsentError struct {
	WorkingDir string
	Commands   []ProjectCommand
	Locked     bool // a settings lock is set
}

func (e *ProjectConsentError) Error() string {
	var b strings.Builder
	b.WriteString("this project's config files ask for commands or provider settings you have not allowed:\n")
	b.WriteString(ListProjectCommands(e.Commands))
	password := ""
	if e.Locked {
		password = "--password <password> "
	}
	fmt.Fprintf(&b, "Review them, then allow them with: rush trust %s--cwd %q", password, e.WorkingDir)
	return b.String()
}

// ListProjectCommands renders one line per command.
func ListProjectCommands(commands []ProjectCommand) string {
	var b strings.Builder
	for _, c := range commands {
		fmt.Fprintf(&b, "  %s: %s: %s\n", printable(c.File), c.Field, c.Text)
	}
	return b.String()
}

// consentValue masks a secret-named literal completely, showing only a pure
// reference ($NAME or ${NAME}) or command substitutions inside it as written,
// never expanded.
func consentValue(v string) string {
	if consentRef(v) {
		return v
	}
	parts := []string{}
	parser := syntax.NewParser()
	word, err := parser.Document(strings.NewReader(v))
	if err == nil && word != nil {
		syntax.Walk(word, func(node syntax.Node) bool {
			if cmd, ok := node.(*syntax.CmdSubst); ok {
				start, end := int(cmd.Pos().Offset()), int(cmd.End().Offset())
				if start >= 0 && end >= start && end <= len(v) {
					parts = append(parts, v[start:end])
				}
			}
			return true
		})
	}
	if len(parts) > 0 {
		return strings.Join(parts, " ")
	}
	return "****"
}

var consentRefPattern = regexp.MustCompile(`^\$(?:[a-zA-Z_][a-zA-Z_0-9]*|\{[a-zA-Z_][a-zA-Z_0-9]*\})$`)

// consentRef reports whether v is only a variable reference ($NAME, ${NAME}).
func consentRef(v string) bool {
	return consentRefPattern.MatchString(v)
}

// describeCommand shows what a command entry runs or connects to: all
// nonsecret env and header literals (URL credentials masked), secret-named
// values masked unless a pure reference or substitution, URLs with
// credentials masked and argument lists with named secret args masked.
func describeCommand(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case map[string]any:
		var parts []string
		for _, name := range sortedKeys(v) {
			switch field := v[name].(type) {
			case string:
				if strings.EqualFold(name, "url") {
					field = secretmask.URL(field, consentValue)
				}
				if (isProcessField(name, true) && !strings.EqualFold(name, "type")) || strings.EqualFold(name, "cmd") {
					parts = append(parts, strings.ToLower(name)+"="+field)
				}
			case []any:
				if strings.EqualFold(name, "args") || strings.EqualFold(name, "cmd") {
					args := make([]string, len(field))
					for i, arg := range field {
						args[i], _ = arg.(string)
					}
					parts = append(parts, fmt.Sprintf("%s=%q", strings.ToLower(name), secretmask.Args(args, consentValue)))
				}
			case map[string]any:
				if !isProcessField(name, true) {
					continue
				}
				var entries []string
				for _, key := range sortedKeys(field) {
					if text, ok := field[key].(string); ok {
						if !secretmask.SecretName(key) || consentRef(text) {
							if strings.Contains(text, "://") {
								text = secretmask.URL(text, consentValue)
							}
							key += "=" + text
						} else {
							key += "=" + consentValue(text)
						}
					}
					entries = append(entries, key)
				}
				parts = append(parts, strings.ToLower(name)+"={"+strings.Join(entries, ", ")+"}")
			}
		}
		return strings.Join(parts, " ")
	}
	return fmt.Sprint(value)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// printable keeps control sequences of a foreign file off the terminal.
func printable(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.QuoteToGraphic(s)
	}
	return s
}

// ConsentWatchInterval is the production poll interval of the project consent
// watcher the app owns. ConsentWatchMinInterval bounds every interval from
// below so a misconfigured caller cannot spin.
const (
	ConsentWatchInterval    = 10 * time.Second
	ConsentWatchMinInterval = time.Second
)

// ConsentWatcher owns a periodic advisory consent check. Use-time admission
// remains the guarantee; Stop cancels and joins the worker.
type ConsentWatcher struct {
	store    *ConfigStore
	onRevoke func()
	baseline *consentArtefact // immutable startup capture for the edge API
	observed *consentArtefact // latest successful read; owned by the poll loop
	cancel   context.CancelFunc
	done     chan struct{}
	stopWait time.Duration // zero means consentStopWait
}

// consentStopWait bounds Stop behind a stuck ledger read or action.
const consentStopWait = 10 * time.Second

// StartConsentWatcher reports observed revoke-shaped ledger transitions.
// It returns nil without captured consent. Its first poll uses the startup
// artefact, not a newer snapshot published by reload. Skipped transitions
// cannot always be inferred from the final ledger; callers retiring live
// effects should use StartConsentReconciliation instead.
func StartConsentWatcher(store *ConfigStore, interval time.Duration, onRevoke func()) *ConsentWatcher {
	if store == nil {
		return nil
	}
	baseline := store.loadSnapshot().consent
	if baseline == nil {
		return nil
	}
	w := &ConsentWatcher{store: store, baseline: baseline, onRevoke: onRevoke}
	return w.startPeriodic(interval, func(ctx context.Context) { w.poll(ctx) })
}

// StartConsentReconciliation runs reconcile on every tick, even when the
// ledger has not changed. The callback should check the admissions pinned
// to live effects, so missed edges and unsuccessful cleanup can be retried.
// It runs serially with a context canceled by Stop, which waits for it to
// return. It must not call Stop itself. A store without captured consent or
// a nil callback does not start a worker. An optional non-nil tick channel
// replaces the periodic timer for this worker only.
func (s *ConfigStore) StartConsentReconciliation(interval time.Duration, reconcile func(context.Context), ticks ...<-chan time.Time) *ConsentWatcher {
	if s == nil || s.loadSnapshot().consent == nil || reconcile == nil {
		return nil
	}
	if len(ticks) != 0 && ticks[0] != nil {
		return (&ConsentWatcher{}).startLoop(ticks[0], func() {}, reconcile)
	}
	return (&ConsentWatcher{}).startPeriodic(interval, reconcile)
}

func (w *ConsentWatcher) startPeriodic(interval time.Duration, check func(context.Context)) *ConsentWatcher {
	ticker := time.NewTicker(max(interval, ConsentWatchMinInterval))
	return w.startLoop(ticker.C, ticker.Stop, check)
}

// startLoop accepts ticks independently of their source; tests drive the
// same worker with a manual channel and no wall-clock ticker.
func (w *ConsentWatcher) startLoop(ticks <-chan time.Time, stopTicks func(), check func(context.Context)) *ConsentWatcher {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		defer stopTicks()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-ticks:
				if !ok || ctx.Err() != nil {
					return
				}
				check(ctx)
			}
		}
	}()
	return w
}

// Stop cancels the poll loop and waits, for a bounded time, for the goroutine
// (and any running action inside poll) to exit; an abandoned action sees the
// canceled context. Safe to call repeatedly and on a nil watcher.
func (w *ConsentWatcher) Stop() {
	if w == nil {
		return
	}
	w.cancel()
	limit := time.NewTimer(cmp.Or(w.stopWait, consentStopWait))
	defer limit.Stop()
	select {
	case <-w.done:
	case <-limit.C:
		slog.Warn("The project consent watcher did not stop in time")
	}
}

// poll re-reads the live record under the consent file lock, compares it to
// the last successful observation (or the startup artefact on the first
// poll), and reports revoke-shaped transitions. Only the loop calls poll
// in production; tests can drive an unstarted watcher directly.
func (w *ConsentWatcher) poll(ctx context.Context) bool {
	baseline := w.baseline
	// The same bounded cross-process lock publish holds, derived from the
	// poll context so Stop interrupts a wedged acquire. The lock is
	// released by the closure's defer, before any comparison or action.
	live, err := func() (*consentArtefact, error) {
		lockCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		lock, err := filelock.AcquireFileLockContext(lockCtx, baseline.path+".lock")
		if err != nil {
			return nil, err
		}
		defer func() { _ = lock.Release() }()
		return readConsentArtefactAt(baseline.path, baseline.project)
	}()
	if err != nil {
		slog.Debug("Cannot read the project consent record for watching", "path", baseline.path, "error", err)
		return false
	}
	prev := w.observed
	if prev == nil {
		prev = baseline
	}
	w.observed = live
	if ctx.Err() != nil || sameArtefact(prev, live) || consentGrantGrew(prev, live) {
		return false
	}
	if w.onRevoke != nil {
		w.onRevoke()
	}
	return true
}

// consentGrantGrew reports whether live is a well-formed grant over prev:
// the epoch moved forward AND prev's grants are a strict subset of live's
// (every hash kept, at least one added). Only a strict grant revokes
// nothing; every other change is revoke-shaped.
func consentGrantGrew(prev, live *consentArtefact) bool {
	if prev == nil || live == nil || live.epoch <= prev.epoch || len(live.grants) <= len(prev.grants) {
		return false
	}
	for hash := range prev.grants {
		if _, ok := live.grants[hash]; !ok {
			return false
		}
	}
	return true
}
