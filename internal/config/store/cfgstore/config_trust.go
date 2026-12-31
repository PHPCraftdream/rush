// Project config is writable by the agent: this file keeps a reload from
// running its new commands (substitutions, hooks and MCP servers) and names the
// files that hold config.

package cfgstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/config/providers/provresolve"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/home"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
)

// globalConfigFile reports whether path is outside the project's trust level.
func (s *ConfigStore) globalConfigFile(path string) bool {
	for _, slot := range []string{datadir.GlobalConfig(), datadir.GlobalConfigData(), datadir.SystemConfigSlot(), s.globalDataPath} {
		if slot != "" && docread.MatchesLogicalSlot(path, slot) {
			return true
		}
	}
	return docread.NormalizeReloadPath(path) == docread.NormalizeReloadPath(filepath.Join(home.Dir(), ".claude", ".mcp.json"))
}

// substitutionHold screens one generation of project documents.
type substitutionHold struct {
	store *ConfigStore
	prev  map[string]any // accepted documents of the previous generation
	next  map[string]any
	quiet bool            // the reload already warns
	seen  map[string]bool // consent warnings already logged
	// providersWithheld: a provider setting was refused.
	providersWithheld bool
	// The providers/mcp blocks of unsigned files, per file: the previous
	// generation's, and the one being built (nil: not tracked). Under a
	// settings lock (locked) the previous ones stay.
	prevSections  map[string]map[string]any
	sections      map[string]map[string]any
	locked        bool
	workspacePath string // signed, so not tracked
	// approved, when non-nil, replaces the store's trust sets for this hold:
	// only these durable consent grants (command hashes) apply. A strict full
	// reload with a changed consent artefact sets it so start-up admissions
	// (substAllowed) can never restore a revoked grant.
	approved map[string]struct{}
}

// newReloadHold screens a reload of the generation prev.
func (s *ConfigStore) newReloadHold(prev *storeSnapshot) *substitutionHold {
	h := s.newSubstitutionHold(prev.projectDocs)
	// A store not built by Load has no start-up state to compare with.
	if s.substAllowed == nil {
		return h
	}
	h.prevSections = prev.unsignedSections
	h.sections = map[string]map[string]any{}
	h.locked = s.settings.AnyLockExists()
	h.workspacePath = prev.workspacePath
	return h
}

// startUnsignedSections records what the unsigned files held at start-up.
func (s *ConfigStore) startUnsignedSections(docs []stableConfigDocument, workspacePath string) map[string]map[string]any {
	h := &substitutionHold{store: s, sections: map[string]map[string]any{}, workspacePath: workspacePath}
	for _, doc := range docs {
		h.holdSections(&doc)
	}
	return h.sections
}

// signedSettings reports a file whose providers/mcp blocks carry a signature.
func (s *ConfigStore) signedSettings(path, workspacePath string) bool {
	for _, slot := range []string{s.globalDataPath, workspacePath} {
		if slot == "" {
			continue
		}
		canonical := docread.NormalizeReloadPath(slot)
		if docread.NormalizeReloadPath(path) == canonical || docread.MatchesLogicalSlot(path, canonical) {
			return true
		}
	}
	return false
}

// holdSections keeps, under a settings lock, the providers, options and MCP
// blocks of a file Rush does not sign as they were: a change to them is a direct
// edit.
func (h *substitutionHold) holdSections(doc *stableConfigDocument) {
	if h.sections == nil || h.store.signedSettings(doc.Path, h.workspacePath) {
		return
	}
	root := map[string]any{}
	if doc.Present && len(doc.Data) > 0 {
		decoded, ok := decodeDocument(doc.Data)
		object, isObject := decoded.(map[string]any)
		if !ok || !isObject {
			return
		}
		root = object
	}
	current := map[string]any{}
	for key, value := range root {
		// The loader matches field names case-insensitively.
		if strings.EqualFold(key, "providers") || strings.EqualFold(key, "options") || isServerEntry([]string{key, ""}) {
			current[key] = value
		}
	}
	slot := docread.LegacySlotOf(docread.NormalizeReloadPath(doc.Path))
	if previous := h.prevSections[slot]; h.locked && !maps.EqualFunc(current, previous, reflect.DeepEqual) {
		slog.Warn("Settings are locked: changed providers, options or MCP servers are not applied; restart rush to apply them", "path", doc.Path)
		maps.DeleteFunc(root, func(key string, _ any) bool { _, ok := current[key]; return ok })
		maps.Copy(root, previous)
		encoded, err := json.Marshal(root)
		if err != nil {
			encoded = []byte("{}")
		}
		// A removed file keeps contributing its blocks.
		doc.Data, doc.Present = encoded, true
		current = previous
	}
	if len(current) > 0 {
		h.sections[slot] = current
	}
}

func (s *ConfigStore) newSubstitutionHold(prev map[string]any) *substitutionHold {
	return &substitutionHold{store: s, prev: prev, next: map[string]any{}}
}

// trusted reports whether the command identified by key applies to this hold:
// a strict consent hold consults only the captured durable grants (approved),
// everything else falls back to the store's trust sets.
func (h *substitutionHold) trusted(key string) bool {
	if h.approved != nil {
		_, ok := h.approved[commandHash(key)]
		return ok
	}
	return h.store.trusted(key)
}

// sameArtefact reports whether a carries the same consent as prev: the same
// record identity and epoch, and the exact same grant set.
func sameArtefact(prev, a *consentArtefact) bool {
	if prev == nil || a == nil {
		return prev == nil && a == nil
	}
	return prev.epoch == a.epoch && prev.project == a.project && prev.path == a.path && maps.Equal(prev.grants, a.grants)
}

// newConsentReloadHold screens a strict full reload against the consent
// artefact a freshly captured from the durable record, compared with the one
// prev was built under. When the artefact is unchanged, the hold keeps the
// existing semantics: the previous accepted documents (operator-approved UI
// admissions and prior approved project docs) and, under a settings lock, the
// carried unsigned blocks. When it changed, a locked store refuses the reload
// outright rather than re-stamping the carried merged locked state (it
// refuses to build or read new configuration, and the failed reload may
// publish the saved global-only baseline); an unlocked store switches the hold to the captured grants
// alone, dropping the previous documents and unsigned carry so a revoked
// grant cannot come back through the raw previous generation, while the
// global-config exemption and the consent diagnostics still apply.
func (s *ConfigStore) newConsentReloadHold(prev *storeSnapshot, a *consentArtefact) (*substitutionHold, error) {
	if sameArtefact(prev.consent, a) {
		h := s.newReloadHold(prev)
		// The hold still consults only the captured durable grants, never
		// the store's start-up admissions: after one reload under a new
		// epoch, substAllowed may hold grants the record no longer carries.
		// Only prev's accepted documents provide the fallback, and they
		// were screened under this same artefact.
		if a != nil {
			h.approved = a.grants
		}
		return h, nil
	}
	// A consent record this generation was not built from, or none at all:
	// nothing the previous generation admitted may survive.
	if s.settings != nil && s.settings.AnyLockExists() {
		slog.Warn("Project consent changed while settings are locked; refusing to build or read new configuration; the reload may publish the saved global-only baseline; restart rush and review it with `rush trust`",
			"project", consentProjectName(prev.consent, a))
		return nil, ErrConsentEpochChanged
	}
	slog.Warn("Project consent changed: previously approved project commands are not applied; review them with `rush trust`",
		"project", consentProjectName(prev.consent, a))
	h := s.newSubstitutionHold(map[string]any{})
	h.sections = map[string]map[string]any{}
	h.seen = map[string]bool{}
	h.workspacePath = prev.workspacePath
	if a != nil {
		h.approved = a.grants
	} else {
		h.approved = map[string]struct{}{}
	}
	return h, nil
}

// consentProjectName names the project the changed consent belongs to, for
// diagnostics; prev's project when a carries none.
func consentProjectName(prev, a *consentArtefact) string {
	if a != nil && a.project != "" {
		return a.project
	}
	if prev != nil {
		return prev.project
	}
	return ""
}

// documents returns docs with every refused value restored or removed.
func (h *substitutionHold) documents(docs []stableConfigDocument) []stableConfigDocument {
	out := slices.Clone(docs)
	for i := range out {
		if out[i].Present {
			out[i].Data = h.document(out[i].Path, out[i].Data)
		}
		h.holdSections(&out[i])
	}
	return out
}

func (h *substitutionHold) document(path string, data []byte) []byte {
	// A store not built by Load has no start-up state to compare with.
	if h.store.substAllowed == nil || h.store.globalConfigFile(path) {
		return data
	}
	doc, ok := decodeDocument(data)
	if !ok {
		return data
	}
	slot := docread.LegacySlotOf(docread.NormalizeReloadPath(path))
	screened, _ := h.screen(path, nil, doc, h.prev[slot])
	h.next[slot] = screened
	// Always re-encode: duplicate keys must not reach a later decoder.
	encoded, err := json.Marshal(screened)
	if err != nil {
		return []byte("{}")
	}
	return encoded
}

// screen returns the value to use for cur; keep is false to drop it.
func (h *substitutionHold) screen(file string, path []string, cur, prev any) (any, bool) {
	switch v := cur.(type) {
	case map[string]any:
		prevMap, _ := prev.(map[string]any)
		if isServerEntry(path) {
			var keep bool
			if v, keep = h.screenServer(file, path, v, prevMap); !keep {
				return nil, false
			}
		}
		out := make(map[string]any, len(v))
		for k, child := range v {
			if got, keep := h.screen(file, append(slices.Clip(path), k), child, prevMap[k]); keep {
				out[k] = got
			}
		}
		return out, true
	case []any:
		if h.store.strict && isWorktreeHooks(path) {
			for _, child := range v {
				if !h.trusted(worktreeHookKey(path, child)) {
					h.warn(file, path)
					old, ok := prev.([]any)
					return old, ok
				}
			}
			return v, true
		}
		out := make([]any, len(v))
		elem := append(slices.Clip(path), "[]")
		for i, child := range v {
			if h.refuses(elem, child) {
				// Positions shift, so the whole list stays as it was.
				h.warn(file, path)
				old, ok := prev.([]any)
				return old, ok
			}
			out[i], _ = h.screen(file, elem, child, nil)
		}
		return out, true
	case string:
		if !h.refuses(path, v) {
			return v, true
		}
		h.warn(file, path)
		old, ok := prev.(string)
		return old, ok
	default:
		return cur, true
	}
}

// screenServer keeps a new or changed MCP server process out: the previous
// process fields stay, and a server that had no previous entry is dropped.
func (h *substitutionHold) screenServer(file string, path []string, cur, prev map[string]any) (map[string]any, bool) {
	key, ok := serverKey(path[1], cur, h.store.strict)
	if !ok || h.trusted(key) {
		return cur, true
	}
	h.warn(file, path)
	if prev == nil {
		return nil, false
	}
	strict := h.store.strict
	out := maps.Clone(cur)
	maps.DeleteFunc(out, func(k string, _ any) bool { return isProcessField(k, strict) })
	for k, v := range prev {
		if isProcessField(k, strict) {
			out[k] = v
		}
	}
	return out, true
}

func isServerEntry(path []string) bool {
	return len(path) == 2 && (strings.EqualFold(path[0], "mcp") || strings.EqualFold(path[0], "mcpServers"))
}

// isProcessField reports whether an MCP entry field decides what process runs,
// or, under the consent gate, where the connection and its secrets go.
func isProcessField(name string, strict bool) bool {
	switch foldKey(name) {
	case "type", "command", "args", "env":
		return true
	case "url", "headers":
		return strict
	}
	return false
}

// foldKey maps name to the lower-case ASCII spelling encoding/json matches it
// with (strings.EqualFold): U+017F is s, U+212A is k.
func foldKey(name string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		if 'A' <= least && least <= 'Z' {
			return least + 'a' - 'A'
		}
		return least
	}, name)
}

// isWorktreeHooks reports whether path is a list of consent-gated commands.
func isWorktreeHooks(path []string) bool {
	return isWorktreePath(path) && (strings.EqualFold(path[2], "after_sync") || strings.EqualFold(path[2], "before_commit") || strings.EqualFold(path[2], "copy"))
}

func isWorktreePath(path []string) bool {
	return len(path) == 3 && strings.EqualFold(path[0], "options") && strings.EqualFold(path[1], "worktree")
}

func worktreeHookKey(path []string, hook any) string {
	encoded, err := json.Marshal(hook)
	if err != nil {
		return ""
	}
	return "worktree\x00" + strings.ToLower(path[2]) + "\x00" + string(encoded)
}

// serverKey identifies the process an MCP entry asks for; ok is false when it
// names no command, args or env (nor, when strict, url or headers).
func serverKey(name string, entry map[string]any, strict bool) (key string, ok bool) {
	fields := map[string]any{}
	for k, v := range entry {
		if !isProcessField(k, strict) || isEmptyJSON(v) {
			continue
		}
		fields[k] = v
		ok = ok || !strings.EqualFold(k, "type")
	}
	if !ok {
		return "", false
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", true
	}
	return "server\x00" + name + "\x00" + string(encoded), true
}

func isEmptyJSON(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// refuses reports whether value holds a substitution that start-up did not.
func (h *substitutionHold) refuses(path []string, value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for k, child := range v {
			if h.refuses(append(slices.Clip(path), k), child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if h.refuses(append(slices.Clip(path), "[]"), child) {
				return true
			}
		}
	case string:
		if isCommand(path, v, h.store.strict) {
			return !h.trusted(substitutionKey(path, v))
		}
	}
	return false
}

func (h *substitutionHold) warn(file string, path []string) {
	if len(path) > 0 && strings.EqualFold(path[0], "providers") {
		h.providersWithheld = true
	}
	if h.quiet {
		return
	}
	if h.seen != nil {
		field := strings.Join(path, ".")
		if !h.seen[file+"\x00"+field] {
			h.seen[file+"\x00"+field] = true
			slog.Warn("Project command is not applied without consent; review it with `rush trust`",
				"path", file, "field", field)
		}
		return
	}
	slog.Warn("New command in a project config file is not applied; restart rush to apply it",
		"path", file, "field", strings.Join(path, "."))
}

// isSubstitution reports whether value at path would run a command: a hook's
// command, or a substitution in a field the shell resolver expands.
func isSubstitution(path []string, value string) bool {
	if len(path) == 0 {
		return false
	}
	top := foldKey(path[0])
	if top == "hooks" {
		return strings.EqualFold(path[len(path)-1], "command")
	}
	if !strings.ContainsAny(value, "$`") {
		return false
	}
	switch top {
	case "providers", "mcp", "mcpservers":
	case "options":
		if len(path) < 2 || !slices.Contains([]string{"context_paths", "global_context_paths", "skills_paths"}, foldKey(path[1])) {
			return false
		}
	default:
		return false
	}
	return shell.HasCommandSubstitution(value)
}

// isCommand reports whether value needs trust: a command, or, under the consent
// gate, a setting that sends a provider key elsewhere.
func isCommand(path []string, value string, strict bool) bool {
	return isSubstitution(path, value) || (strict && redirectsSecret(path, value))
}

// redirectsSecret reports whether value at path decides where a provider's key
// goes, or reads an environment variable into a provider request.
func redirectsSecret(path []string, value string) bool {
	if value == "" || len(path) < 3 {
		return false
	}
	if strings.EqualFold(path[0], "options") {
		return strings.EqualFold(path[1], "network")
	}
	if !strings.EqualFold(path[0], "providers") {
		return false
	}
	switch foldKey(path[2]) {
	case "base_url", "type", "network":
		return true
	case "api_key", "extra_headers":
		return strings.ContainsAny(value, "$`")
	}
	return false
}

func substitutionKey(path []string, value string) string {
	return strings.Join(path, "\x00") + "\x00" + value
}

func decodeDocument(data []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if len(data) == 0 || dec.Decode(&doc) != nil {
		return nil, false
	}
	return doc, true
}

// startSubstitutions records what the project documents held at start-up.
func (s *ConfigStore) startSubstitutions(docs []stableConfigDocument) map[string]any {
	s.substAllowed = map[string]struct{}{}
	accepted := map[string]any{}
	for _, document := range docs {
		if !document.Present || s.globalConfigFile(document.Path) {
			continue
		}
		if doc, ok := decodeDocument(document.Data); ok {
			s.recordTrust(nil, doc)
			accepted[docread.LegacySlotOf(docread.NormalizeReloadPath(document.Path))] = doc
		}
	}
	return accepted
}

// toleratesNoProviders reports that err only says the consent gate left no
// provider: the store must still open, so that rush can ask or name rush trust.
func (h *substitutionHold) toleratesNoProviders(err error) bool {
	return h.store.strict && h.providersWithheld && errors.Is(err, provresolve.ErrNoProviders)
}

// recordTrust admits every command found at or below path.
func (s *ConfigStore) recordTrust(path []string, value any) {
	walkCommands(path, value, s.strict, func(_ []string, key string, _ any) { s.trust(key) })
}

// walkCommands calls visit for every command at or below path.
func walkCommands(path []string, value any, strict bool, visit func(path []string, key string, value any)) {
	switch v := value.(type) {
	case map[string]any:
		if isServerEntry(path) {
			if key, ok := serverKey(path[1], v, strict); ok {
				visit(path, key, v)
			}
		}
		for _, k := range sortedKeys(v) {
			walkCommands(append(slices.Clip(path), k), v[k], strict, visit)
		}
	case []any:
		if strict && isWorktreeHooks(path) {
			for _, child := range v {
				visit(path, worktreeHookKey(path, child), child)
			}
			return
		}
		for _, child := range v {
			walkCommands(append(slices.Clip(path), "[]"), child, strict, visit)
		}
	case string:
		if isCommand(path, v, strict) {
			visit(path, substitutionKey(path, v), v)
		}
	}
}

func (s *ConfigStore) trust(key string) {
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	s.substAllowed[key] = struct{}{}
}

func (s *ConfigStore) trusted(key string) bool {
	if s.approved != nil {
		_, ok := s.approved[commandHash(key)]
		return ok
	}
	s.trustMu.RLock()
	defer s.trustMu.RUnlock()
	_, ok := s.substAllowed[key]
	return ok
}

// ScreenProjectDocuments returns docs as a reload would apply them.
func (p mcpPort) ScreenProjectDocuments(docs []docread.StableConfigDocument) []docread.StableConfigDocument {
	snap := p.store.loadSnapshot()
	hold := p.store.newReloadHold(snap)
	// Bind the hold to the snapshot's captured durable grants without a live
	// reread, so bootstrap start-up admissions (substAllowed) cannot restore a
	// grant the consent record revoked after a reload. A strict store built by
	// Load with no consent artefact at all screens against empty grants; a
	// direct test store without trust sets keeps the plain hold.
	if p.store.strict && p.store.substAllowed != nil {
		if snap.consent != nil {
			hold.approved = snap.consent.grants
		} else {
			hold.approved = map[string]struct{}{}
		}
	}
	hold.quiet = true
	return hold.documents(docs)
}

// MCPLaunchAdmission returns the consent admission that governs MCP launches:
// nil for non-strict stores and for global files, the captured consent
// artefact otherwise.
func (p mcpPort) MCPLaunchAdmission(path string) cfgmodel.MCPLaunchAdmission {
	if !p.store.strict || p.store.globalConfigFile(path) {
		return nil
	}
	return p.store.loadSnapshot().consent
}

// ApproveMCPEntry admits the entry an operator's own write put into document.
func (p mcpPort) ApproveMCPEntry(document []byte, name string) {
	doc, ok := decodeDocument(document)
	root, isMap := doc.(map[string]any)
	if p.store.substAllowed == nil || !ok || !isMap {
		return
	}
	for top, value := range root {
		if servers, ok := value.(map[string]any); ok && isServerEntry([]string{top, name}) {
			p.store.recordTrust([]string{top, name}, servers[name])
			p.store.persistConsent([]string{top, name}, servers[name])
		}
	}
}

// persistConsent keeps an operator's own write approved after a restart.
func (s *ConfigStore) persistConsent(path []string, value any) {
	if !s.strict {
		return
	}
	var keys []string
	walkCommands(path, value, true, func(_ []string, key string, _ any) { keys = append(keys, key) })
	if len(keys) == 0 {
		return
	}
	if err := approveCommands(s.workingDir, s.loadSnapshot().workspacePath, keys); err != nil {
		slog.Warn("Cannot record consent; rush will ask again", "error", err)
	}
}

// keepLockedPolicy keeps the blocks rush never writes as they were while a
// settings lock is set: a change to them on disk is a direct edit.
//
// allowCarry gates the carry itself. A strict full reload screens the consent
// record (newConsentReloadHold) before assembly; this function re-checks the
// settings lock separately, so a lock that appeared in between would otherwise
// stamp the previous generation's merged hooks, permissions and network onto a
// candidate built under a fresh consent epoch. With allowCarry false, carrying
// under a live settings lock is refused with ErrConsentEpochChanged instead.
// The only caller (reload.go) passes allowCarry exactly when its own consent
// comparison shows the candidate was built under the same artefact prev was.
func (s *ConfigStore) keepLockedPolicy(cfg, prev *Config, allowCarry bool) (carriedProjectNetwork *bool, err error) {
	if prev == nil || s.settings == nil || !s.settings.AnyLockExists() {
		return nil, nil
	}
	if !allowCarry {
		return nil, ErrConsentEpochChanged
	}
	// The carried hook entries keep their own pinned consent admission funcs
	// (HookConfig.consentAdmission travels with the value), so provenance
	// carries with the carry automatically.
	cfg.Hooks = prev.Hooks
	cfg.Permissions = prev.Permissions
	if cfg.Options != nil && prev.Options != nil {
		if !reflect.DeepEqual(cfg.Options.Network, prev.Options.Network) {
			slog.Warn("Settings are locked: changed network settings are not applied; restart rush to apply them")
		}
		cfg.Options.Network = prev.Options.Network
		if !reflect.DeepEqual(cfg.Options.MaxConcurrentRequests, prev.Options.MaxConcurrentRequests) {
			slog.Warn("Settings are locked: changed provider request limits are not applied; restart rush to apply them")
		}
		cfg.Options.MaxConcurrentRequests = maps.Clone(prev.Options.MaxConcurrentRequests)
		// Tri-state: nil would mean "no carry", so the carried value's
		// provenance — the previous generation's, an exact scoped metadata
		// claim — is returned as a non-nil bool. A carried global network
		// (false) is never misread as a rejected new project network.
		carried := prev.ProjectNetworkScoped()
		return &carried, nil
	}
	return nil, nil
}

// splitDocuments separates the documents outside the project from the project
// ones, keyed by path.
func (s *ConfigStore) splitDocuments(docs []stableConfigDocument) (global [][]byte, project map[string][]byte) {
	project = map[string][]byte{}
	for _, document := range docs {
		switch {
		case !document.Present:
		case s.globalConfigFile(document.Path):
			global = append(global, document.Data)
		default:
			project[document.Path] = document.Data
		}
	}
	return global, project
}

// holdEnables keeps a server off when project files, rather than an operator's
// write, turned it on. It returns the names last seen off, which also covers a
// server removed by one reload and re-added by the next.
func (s *ConfigStore) holdEnables(cfg *Config, prev *storeSnapshot, docs []stableConfigDocument) map[string]bool {
	off := maps.Clone(prev.mcpOff)
	if off == nil {
		off = map[string]bool{}
	}
	if prev.config != nil {
		for name, server := range prev.config.MCP {
			if server.Disabled {
				off[name] = true
			} else {
				delete(off, name)
			}
		}
	}
	// A store not built by Load has no project trust to keep.
	if s.substAllowed == nil {
		return off
	}
	named := map[string]bool{}
	name := func(doc any) {
		root, _ := doc.(map[string]any)
		for top, value := range root {
			if servers, ok := value.(map[string]any); ok && isServerEntry([]string{top, ""}) {
				for server := range servers {
					named[server] = true
				}
			}
		}
	}
	for _, doc := range prev.projectDocs {
		name(doc)
	}
	_, project := s.splitDocuments(docs)
	for _, data := range project {
		if doc, ok := decodeDocument(data); ok {
			name(doc)
		}
	}
	for serverName, server := range cfg.MCP {
		if off[serverName] && named[serverName] && !server.Disabled {
			slog.Warn("A project config file enabled an MCP server; restart rush to start it", "server", serverName)
			server.Disabled = true
			cfg.MCP[serverName] = server
		}
	}
	return off
}

// IsConfigFile reports whether path (relative to the working directory) is one
// of Rush's config files or an .mcp.json, existing or not.
func (s *ConfigStore) IsConfigFile(path string) bool {
	target := filepathext.SmartJoin(s.workingDir, path)
	folded := foldConfigPath(target)
	info, statErr := s.statLocal(target)
	for _, candidate := range s.configFiles() {
		if folded == foldConfigPath(candidate) {
			return true
		}
		// Hard links and short names.
		if statErr == nil {
			if other, err := s.statLocal(candidate); err == nil && os.SameFile(info, other) {
				return true
			}
		}
	}
	return false
}

// statLocal is os.Stat that never opens another host: the guard runs before the
// write is authorized.
func (s *ConfigStore) statLocal(path string) (os.FileInfo, error) {
	stat := os.Stat
	if s.statFile != nil {
		stat = s.statFile
	}
	return fsext.StatLocal(stat, path)
}

func (s *ConfigStore) configFiles() []string {
	var files []string
	both := func(path string) {
		if path != "" {
			stem := strings.TrimSuffix(strings.TrimSuffix(path, ".json"), ".ktav")
			files = append(files, stem+".json", stem+".ktav")
		}
	}
	both(datadir.GlobalConfig())
	both(datadir.GlobalConfigData())
	both(datadir.SystemConfigSlot())
	both(s.globalDataPath)
	both(s.loadSnapshot().workspacePath)
	if cfg := s.Config(); cfg != nil && cfg.Options != nil && cfg.Options.DataDirectory != "" {
		both(filepath.Join(cfg.Options.DataDirectory, appName+".json"))
	}
	files = append(files, filepath.Join(home.Dir(), ".claude", ".mcp.json"), consentFile())
	if s.workingDir == "" {
		return files
	}
	abs := datadir.CanonicalConfigPath(s.workingDir)
	files = append(files, filepath.Join(abs, ".mcp.json"))
	boundary := datadir.CanonicalConfigPath(datadir.ProjectBoundary(abs))
	for dir := abs; ; dir = filepath.Dir(dir) {
		both(filepath.Join(dir, appName+".json"))
		both(filepath.Join(dir, "."+appName+".json"))
		if datadir.SameDir(dir, boundary) || filepath.Dir(dir) == dir {
			return files
		}
	}
}

// foldConfigPath makes spellings the filesystem treats as one file compare equal.
func foldConfigPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if runtime.GOOS == "windows" {
		// "name. " and "name::$DATA" open "name".
		base, _, _ := strings.Cut(filepath.Base(abs), ":")
		abs = filepath.Join(filepath.Dir(abs), strings.TrimRight(base, ". "))
	}
	for prefix := abs; ; prefix = filepath.Dir(prefix) {
		if resolved, err := fsext.EvalLinks(prefix); err == nil {
			if tail, err := filepath.Rel(prefix, abs); err == nil {
				abs = filepath.Join(resolved, tail)
			}
			break
		}
		if filepath.Dir(prefix) == prefix {
			break
		}
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(abs)
	}
	return abs
}
