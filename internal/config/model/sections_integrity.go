package cfgmodel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// SectionsRevKey is the settings field signing the providers and mcp blocks.
// It is separate from CacheRevKey because it is checked only under a lock.
const SectionsRevKey = "cache_tag"

var ErrProvidersEditedDirectly = errors.New("providers and MCP servers cannot be changed by editing the settings file directly while settings are locked; ask the user")

// canonicalSections ignores number spelling: Ktav rewrites it on disk.
func canonicalSections(data []byte) (string, bool, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return "", false, err
	}
	sections := map[string]any{}
	for field, raw := range document {
		// The loader matches field names case-insensitively.
		if !strings.EqualFold(field, "providers") && !strings.EqualFold(field, "mcp") {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", false, err
		}
		if object, isObject := value.(map[string]any); value == nil || isObject && len(object) == 0 {
			continue
		}
		sections[field] = value
	}
	if len(sections) == 0 {
		return "", false, nil
	}
	encoded, err := json.Marshal(sections)
	if err != nil {
		return "", false, err
	}
	return "sections-v1|" + string(encoded), true, nil
}

// ApplySectionsIntegrity signs the providers and mcp blocks of doc.
func ApplySectionsIntegrity(doc string) (string, error) {
	canonical, present, err := canonicalSections([]byte(doc))
	if err != nil {
		return "", fmt.Errorf("failed to canonicalize provider settings: %w", err)
	}
	if present {
		return sjson.Set(doc, SectionsRevKey, modelsIntegritySignature(canonical))
	}
	return sjson.Delete(doc, SectionsRevKey)
}

// SectionsIntegrityOf checks the providers/mcp signature. acceptUnsigned
// admits a document locked before the signature existed.
func SectionsIntegrityOf(data []byte, acceptUnsigned bool) error {
	canonical, present, err := canonicalSections(data)
	if err != nil {
		return ErrProvidersEditedDirectly
	}
	rev := gjson.GetBytes(data, SectionsRevKey)
	if !rev.Exists() {
		if present && !acceptUnsigned {
			return ErrProvidersEditedDirectly
		}
		return nil
	}
	if rev.Type != gjson.String || rev.String() != modelsIntegritySignature(canonical) {
		return ErrProvidersEditedDirectly
	}
	return nil
}

// SectionsUnsigned reports signable blocks with no signature yet.
func SectionsUnsigned(data []byte) bool {
	_, present, err := canonicalSections(data)
	return err == nil && present && !gjson.GetBytes(data, SectionsRevKey).Exists()
}

type MCPConfig struct {
	Command       string            `json:"command,omitempty" jsonschema:"description=Command to execute for stdio MCP servers,example=npx"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"description=Environment variables to set for the MCP server"`
	Args          []string          `json:"args,omitempty" jsonschema:"description=Arguments to pass to the MCP server command"`
	Type          MCPType           `json:"type" jsonschema:"required,description=Type of MCP connection,enum=stdio,enum=sse,enum=http,default=stdio"`
	URL           string            `json:"url,omitempty" jsonschema:"description=URL for HTTP or SSE MCP servers,format=uri,example=http://localhost:3000/mcp"`
	Disabled      bool              `json:"disabled,omitempty" jsonschema:"description=Whether this MCP server is disabled,default=false"`
	DisabledTools []string          `json:"disabled_tools,omitempty" jsonschema:"description=List of tools from this MCP server to disable,example=get-library-doc"`
	EnabledTools  []string          `json:"enabled_tools,omitempty" jsonschema:"description=Allow list of tools from this MCP server,example=get-library-doc"`
	Timeout       int               `json:"timeout,omitempty" jsonschema:"description=Timeout in seconds for MCP server connections,default=15,example=30,example=60,example=120"`

	// EnabledInCLI opts this server into non-interactive invocations
	// (`rush run` and every other CLI subcommand except the bare `rush`
	// that starts the web UI). Off by default: most MCP servers are
	// useful to a human chatting in the web UI but add nothing to an
	// unattended coding agent, while still paying real startup cost — a
	// stdio server spawns its own child process on every single
	// invocation regardless of whether the task ever calls it (measured:
	// an npx-launched Node MCP server commits ~90-100MB, more than
	// rush's own process). Interactive web/TUI sessions are NEVER
	// affected by this field — they always start every non-disabled
	// server, exactly as before. `rush run --all-mcp` overrides this
	// gate for a single invocation when that run genuinely needs it.
	EnabledInCLI bool `json:"enabled_in_cli,omitempty" jsonschema:"description=Whether this server starts during non-interactive CLI invocations (rush run and other CLI subcommands). Off by default -- interactive web/TUI sessions always start non-disabled servers regardless. Override for one run with --all-mcp.,default=false"`

	// Headers are HTTP headers for HTTP/SSE MCP servers. Values run
	// through shell expansion at MCP startup, so $VAR and $(cmd)
	// work. A header whose value resolves to the empty string (unset
	// bare $VAR under lenient nounset, $(echo), or literal "") is
	// omitted from the outgoing request rather than sent as
	// "Header:".
	Headers map[string]string `json:"headers,omitempty" jsonschema:"description=HTTP headers for HTTP/SSE MCP servers"`

	// Source tracks where this config came from (runtime only, not serialized).
	Source MCPSource `json:"-"`

	// launchAdmission carries the launch admission attached to this
	// definition (consent artefact and the like). Runtime only, never
	// serialized. Contract with the launch gate (see AuthorizeLaunch and
	// the mcpdial transport): the attached value must be an immutable,
	// comparable ARTEFACT — never a callback or closure — so two configs
	// built independently from the same admission stay
	// reflect.DeepEqual-equal and the config-identity comparisons the
	// MCP lifecycle relies on (INV-24) are unaffected. Attach and carry
	// it only through the WithLaunchAdmission / WithLaunchAdmissionFrom
	// accessors: a whole-struct replacement that rebuilds the value
	// field-by-field must copy it explicitly or the gate silently
	// disappears (fail-open).
	launchAdmission MCPLaunchAdmission `json:"-"`
}

// MCPLaunchAdmission authorizes one MCP server launch (substitution,
// process start, connection). Implementations must be short, never cache
// a verdict, and consult their authority fresh on every call: this is the
// use-time consent gate for MCP, evaluated once per launch and once per
// command substitution and once per connection attempt. A denial should
// carry its concrete reason (e.g. a consent error); the launch path wraps
// it with ErrMCPLaunchDenied so callers classify it as terminal without
// knowing the authority.
type MCPLaunchAdmission interface {
	AuthorizeMCPLaunch(context.Context) error
}

// ErrMCPLaunchDenied marks a terminal MCP launch-admission denial. It is
// deliberately distinct from ErrMCPMutationStale: the admission retry loop
// must never re-run a refused launch, and the paced reconnect path treats
// it like any failed start (mark StateError, pause, re-authorize fresh on
// the next attempt — recovery after a matching grant or a new config is
// never blocked by the stale error itself).
var ErrMCPLaunchDenied = errors.New("mcp launch admission denied")

// LaunchAdmission returns the launch admission attached to m, or nil.
func (m MCPConfig) LaunchAdmission() MCPLaunchAdmission {
	return m.launchAdmission
}

// WithLaunchAdmission returns a copy of m carrying admission. The receiver
// is not mutated.
func (m MCPConfig) WithLaunchAdmission(admission MCPLaunchAdmission) MCPConfig {
	m.launchAdmission = admission
	return m
}

// WithLaunchAdmissionFrom returns a copy of m carrying source's launch
// admission (value-copy accessor for whole-struct replacements such as the
// UpdateMCP fallback path, which rebuild the definition field-by-field and
// would otherwise drop the gate).
func (m MCPConfig) WithLaunchAdmissionFrom(source MCPConfig) MCPConfig {
	m.launchAdmission = source.launchAdmission
	return m
}

// AuthorizeLaunch consults m's launch admission, wrapping a denial with
// ErrMCPLaunchDenied so it stays terminal and distinct from
// ErrMCPMutationStale. A nil admission (global servers, or a definition
// whose origin never attached an artefact) authorizes: the gate is
// consent-scoped, not a global launch tax. Caller cancellation is
// returned unwrapped.
func (m MCPConfig) AuthorizeLaunch(ctx context.Context) error {
	if m.launchAdmission == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.launchAdmission.AuthorizeMCPLaunch(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrMCPLaunchDenied, err)
	}
	return nil
}
