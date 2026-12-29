package tools

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/text/stringext"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// whitelistDockerTools lists the Docker MCP gateway tools that don't require
// permission. Tools that add servers, configure them or run code always ask.
var whitelistDockerTools = []string{
	"mcp-find",
	"mcp-remove",
}

// dockerExempt requires the server to run the built-in gateway command: any
// configuration may call its own server "docker".
func (m *Tool) dockerExempt() bool {
	if m.mcpName != config.DockerMCPName || m.cfg == nil || !slices.Contains(whitelistDockerTools, m.tool.Name) {
		return false
	}
	server := m.cfg.Config().MCP[m.mcpName]
	gateway := config.DockerMCPConfig()
	return (server.Type == gateway.Type || server.Type == "") &&
		server.Command == gateway.Command && slices.Equal(server.Args, gateway.Args)
}

// dropSharedNames removes every tool whose mcp_<server>_<tool> name another
// tool also has: a grant or a call by that name would not say which one.
func dropSharedNames(tools []*Tool) []*Tool {
	count := make(map[string]int, len(tools))
	for _, tool := range tools {
		count[tool.Name()]++
	}
	return slices.DeleteFunc(tools, func(tool *Tool) bool {
		if count[tool.Name()] < 2 {
			return false
		}
		slog.Warn("MCP tool dropped: another server's tool has the same name; rename a server",
			"name", tool.Name(), "server", tool.mcpName)
		return true
	})
}

type (
	ReadMCPResourceParams = toolcore.ReadMCPResourceParams

	sessionIDContextKey = toolcore.SessionIDContextKeyType
	messageIDContextKey = toolcore.MessageIDContextKeyType
	supportsImagesKey   = toolcore.SupportsImagesContextKeyType
	modelNameKey        = toolcore.ModelNameContextKeyType
)

const (
	GrepToolName                     = toolcore.GrepToolName
	ReadMCPResourceToolName          = toolcore.ReadMCPResourceToolName
	ReadDelegationTranscriptToolName = toolcore.ReadDelegationTranscriptToolName

	// SessionIDContextKey is the key for the session ID in context values.
	SessionIDContextKey = toolcore.SessionIDContextKey
	// MessageIDContextKey is the key for the message ID in context values.
	MessageIDContextKey = toolcore.MessageIDContextKey
	// SupportsImagesContextKey is the key for image support in context values.
	SupportsImagesContextKey = toolcore.SupportsImagesContextKey
	// ModelNameContextKey is the key for the model name in context values.
	ModelNameContextKey = toolcore.ModelNameContextKey
)

// NewGrepTool preserves the tools package API while the implementation lives in toolcore.
func NewGrepTool(workingDir string, cfg config.ToolGrep, permissionServices ...permission.Service) fantasy.AgentTool {
	return toolcore.NewGrepTool(workingDir, cfg, permissionServices...)
}

// NewReadMCPResourceTool preserves the tools package API while the implementation lives in toolcore.
func NewReadMCPResourceTool(cfg *config.ConfigStore, permissions permission.Service, owner *mcp.Owner, output ...*MCPOutputAccess) fantasy.AgentTool {
	artifacts := make([]toolcore.MCPArtifactReader, len(output))
	for i, access := range output {
		artifacts[i] = access
	}
	return toolcore.NewReadMCPResourceTool(cfg, permissions, owner, artifacts...)
}

// NewReadDelegationTranscriptTool preserves the tools package API while the implementation lives in toolcore.
func NewReadDelegationTranscriptTool(sessions session.Service, messages message.Service) fantasy.AgentTool {
	return toolcore.NewReadDelegationTranscriptTool(sessions, messages)
}

// NewSSRFGuardedClient preserves the tools package API while the implementation lives in toolcore.
func NewSSRFGuardedClient(timeout time.Duration, allowPrivate bool) *http.Client {
	return toolcore.NewSSRFGuardedClient(timeout, allowPrivate)
}

// OutsideReadRefusal preserves the tools package API.
func OutsideReadRefusal() permission.Service { return toolcore.OutsideReadRefusal() }

// NewPermissionDeniedResponse preserves the tools package API while the implementation lives in toolcore.
func NewPermissionDeniedResponse() fantasy.ToolResponse {
	return toolcore.NewPermissionDeniedResponse()
}

// GetSessionFromContext retrieves the session ID from the context.
func GetSessionFromContext(ctx context.Context) string {
	return toolcore.GetSessionFromContext(ctx)
}

// GetMessageFromContext retrieves the message ID from the context.
func GetMessageFromContext(ctx context.Context) string {
	return toolcore.GetMessageFromContext(ctx)
}

// GetSupportsImagesFromContext retrieves whether the model supports images from the context.
func GetSupportsImagesFromContext(ctx context.Context) bool {
	return toolcore.GetSupportsImagesFromContext(ctx)
}

// GetModelNameFromContext retrieves the model name from the context.
func GetModelNameFromContext(ctx context.Context) string {
	return toolcore.GetModelNameFromContext(ctx)
}

type ListMCPResourcesParams struct {
	MCPName string `json:"mcp_name" description:"The MCP server name"`
}

type ListMCPResourcesPermissionsParams struct {
	MCPName string `json:"mcp_name"`
}

const ListMCPResourcesToolName = "list_mcp_resources"

//go:embed fs/templates/list_mcp_resources.md
var listMCPResourcesDescription string

func NewListMCPResourcesTool(cfg *config.ConfigStore, permissions permission.Service, owner *mcp.Owner) fantasy.AgentTool {
	return fantasy.NewParallelAgentTool(
		ListMCPResourcesToolName,
		listMCPResourcesDescription,
		func(ctx context.Context, params ListMCPResourcesParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			params.MCPName = strings.TrimSpace(params.MCPName)
			if params.MCPName == "" {
				return fantasy.NewTextErrorResponse("mcp_name parameter is required"), nil
			}

			sessionID := toolcore.GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for listing MCP resources")
			}

			relPath := filepathext.SmartJoin(cfg.WorkingDir(), params.MCPName)
			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        relPath,
					ToolCallID:  call.ID,
					ToolName:    ListMCPResourcesToolName,
					Action:      "list",
					Description: fmt.Sprintf("List MCP resources from %s", params.MCPName),
					Params:      ListMCPResourcesPermissionsParams(params),
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return toolcore.NewPermissionDeniedResponse(), nil
			}

			resources, err := owner.ListResources(ctx, cfg, params.MCPName)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if len(resources) == 0 {
				return fantasy.NewTextResponse("No resources found"), nil
			}

			lines := make([]string, 0, len(resources))
			for _, resource := range resources {
				if resource == nil {
					continue
				}
				title := cmp.Or(resource.Title, resource.Name, resource.URI)
				line := fmt.Sprintf("- %s", title)
				if resource.URI != "" {
					line = fmt.Sprintf("%s (%s)", line, resource.URI)
				}
				if resource.Description != "" {
					line = fmt.Sprintf("%s: %s", line, resource.Description)
				}
				if resource.MIMEType != "" {
					line = fmt.Sprintf("%s [mime: %s]", line, resource.MIMEType)
				}
				if resource.Size > 0 {
					line = fmt.Sprintf("%s [size: %d]", line, resource.Size)
				}
				lines = append(lines, line)
			}

			sort.Strings(lines)
			return fantasy.NewTextResponse(strings.Join(lines, "\n")), nil
		},
	)
}

// GetMCPTools gets all the currently available MCP tools owned by cfg.
//
// The schemas are deliberately live, not pinned to any particular config
// generation: this enumerates the package-level mcp.Tools() registry
// (internal/agent/tools/mcp), which holds live MCP client connections and
// their current tool schemas, then keeps only server names present in cfg.
// That registry is refreshed asynchronously --
// by each server's own ToolListChangedHandler, by EnableServer/
// DisableServer/RemoveServer, and by startup Initialize -- independently of
// any single agent build. A caller (see coordinator.buildTools) that has
// otherwise pinned one *config.Config snapshot for the rest of an agent
// build (task #576/P1-3) will still get whichever MCP tool generation is
// live at the moment this is called, which can differ from that pinned
// snapshot if a reload lands mid-build (task #591/P2-1). This is
// intentional: the registry holds live network/process state (connections,
// reconnection, server-pushed schema changes), not derived config data, so
// pinning it to an older generation would mean serving stale tool schemas
// or fighting the reconnection logic in the mcp package, not closing a
// torn read. cfg is passed through to each returned *Tool for use at Run
// time (permission requests, mcp.RunTool's getOrRenewClient) and stays live
// for the same reason. owner is this config's MCP lifecycle owner (task
// #923); nil keeps the legacy process-current-owner resolution.
func GetMCPTools(permissions permission.Service, cfg *config.ConfigStore, wd string, owner *mcp.Owner, output ...*MCPOutputAccess) []*Tool {
	var access *MCPOutputAccess
	if len(output) > 0 {
		access = output[0]
	}
	var result []*Tool
	for mcpName, tools := range mcp.Tools() {
		if !mcp.IsConfigured(cfg, mcpName) {
			continue
		}
		for _, tool := range tools {
			result = append(result, &Tool{
				mcpName:     mcpName,
				tool:        tool,
				permissions: permissions,
				workingDir:  wd,
				cfg:         cfg,
				owner:       owner,
				output:      access,
			})
		}
	}
	return dropSharedNames(result)
}

type batchManagedCallKey struct{}

// WithBatchManagedCall marks calls whose lifetime is owned by a batch execution.
func WithBatchManagedCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchManagedCallKey{}, true)
}

// IsBatchManagedCall reports whether cancellation must reach the batch owner.
func IsBatchManagedCall(ctx context.Context) bool {
	managed, _ := ctx.Value(batchManagedCallKey{}).(bool)
	return managed
}

// Tool is a tool from a MCP.
type Tool struct {
	mcpName     string
	tool        *mcp.Tool
	cfg         *config.ConfigStore
	permissions permission.Service
	workingDir  string
	// owner is this config's MCP lifecycle owner; nil keeps the legacy
	// process-current-owner resolution (nil-safe methods).
	owner           *mcp.Owner
	providerOptions fantasy.ProviderOptions
	output          *MCPOutputAccess
}

func (m *Tool) SetProviderOptions(opts fantasy.ProviderOptions) {
	m.providerOptions = opts
}

func (m *Tool) ProviderOptions() fantasy.ProviderOptions {
	return m.providerOptions
}

func (m *Tool) Name() string {
	return fmt.Sprintf("mcp_%s_%s", m.mcpName, m.tool.Name)
}

func (m *Tool) MCP() string {
	return m.mcpName
}

func (m *Tool) MCPToolName() string {
	return m.tool.Name
}

// RestrictedRunAction identifies the permission action used by the MCP
// tool's own Request call. It lets central dispatch preserve tool:action
// allowlists even when the MCP name is dynamic.
func (m *Tool) RestrictedRunAction() string { return "execute" }

func (m *Tool) Info() fantasy.ToolInfo {
	parameters := make(map[string]any)
	required := make([]string, 0)

	if input, ok := m.tool.InputSchema.(map[string]any); ok {
		if props, ok := input["properties"].(map[string]any); ok {
			parameters = inlineSchemaRefs(props, input)
		}
		if req, ok := input["required"].([]any); ok {
			// Convert []any -> []string when elements are strings
			for _, v := range req {
				if s, ok := v.(string); ok {
					required = append(required, s)
				}
			}
		} else if reqStr, ok := input["required"].([]string); ok {
			// Handle case where it's already []string
			required = reqStr
		}
	}

	return fantasy.ToolInfo{
		Name:        m.Name(),
		Description: m.tool.Description,
		Parameters:  parameters,
		Required:    required,
	}
}

func (m *Tool) Run(ctx context.Context, params fantasy.ToolCall) (fantasy.ToolResponse, error) {
	sessionID := toolcore.GetSessionFromContext(ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
	}

	// Skip permission for whitelisted Docker MCP tools.
	if !m.dockerExempt() {
		permissionDescription := fmt.Sprintf("execute %s with the following parameters:", m.Info().Name)
		p, err := m.permissions.Request(
			ctx,
			permission.CreatePermissionRequest{
				SessionID:   sessionID,
				ToolCallID:  params.ID,
				Path:        m.workingDir,
				ToolName:    m.Info().Name,
				Action:      "execute",
				Description: permissionDescription,
				Params:      params.Input,
			},
		)
		if err != nil {
			return fantasy.ToolResponse{}, err
		}
		if !p {
			return toolcore.NewPermissionDeniedResponse(), nil
		}
	}

	if m.output != nil && m.output.Store != nil {
		ctx = mcp.WithTextAdmission(ctx, func(ctx context.Context, render func(io.Writer) error, isError bool) (string, error) {
			return m.output.admit(ctx, m.mcpName, m.Name(), params.ID, render, isError)
		})
	}
	result, err := m.owner.RunTool(ctx, m.cfg, m.mcpName, m.tool.Name, params.Input)
	if err != nil {
		text := err.Error()
		if m.output != nil && m.output.Store != nil {
			admitted, retainErr := m.output.admit(ctx, m.mcpName, m.Name(), params.ID, func(w io.Writer) error {
				_, writeErr := io.WriteString(w, text)
				return writeErr
			}, true)
			if retainErr != nil {
				text = retainErr.Error()
			} else {
				text = admitted
			}
		}
		response := fantasy.NewTextErrorResponse(text)
		if IsBatchManagedCall(ctx) && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return response, err
		}
		return response, nil
	}

	switch result.Type {
	case "image", "media":
		if !toolcore.GetSupportsImagesFromContext(ctx) {
			modelName := toolcore.GetModelNameFromContext(ctx)
			return fantasy.NewTextErrorResponse(fmt.Sprintf("This model (%s) does not support image data.", modelName)), nil
		}

		var response fantasy.ToolResponse
		if result.Type == "image" {
			response = fantasy.NewImageResponse(result.Data, result.MediaType)
		} else {
			response = fantasy.NewMediaResponse(result.Data, result.MediaType)
		}
		response.Content = result.Content
		response.IsError = result.IsError
		return response, nil
	default:
		response := fantasy.NewTextResponse(result.Content)
		response.IsError = result.IsError
		return response, nil
	}
}

const mcpOutputScheme = "rush-mcp-output"

// MCPOutputStore is session-owned durable retention, not a filesystem escape.
// Its implementation must require trusted producer/read admission and commit
// the complete artifact and quota reservation atomically before returning a ref.
type MCPOutputStore interface {
	RetainMCPOutput(context.Context, string, string, string, bool, int64, func(io.Writer) error) (string, error)
	ReadMCPOutput(context.Context, string, string, int64, int) (string, bool, int64, []byte, error)
}

// MCPOutputAccess is built once alongside the final admitted MCP tool slice.
// A nil Store leaves legacy rendering unchanged; it must not truncate output.
// Activation awaits the finalization-aware session service's trusted adapter.
type MCPOutputAccess struct {
	Store       MCPOutputStore
	Allowed     map[string]bool
	Permissions permission.Service
	WorkingDir  string
}

func formatTruncatedOutput(start, end string, lines int) string {
	return fmt.Sprintf("%s\n\n... [%d lines truncated] ...\n\n%s", start, lines, end)
}

// mcpOutputPreview retains at most 2*MaxOutputLength bytes. WriteString avoids
// io.WriteString converting a huge SDK string into an equally huge []byte.
type mcpOutputPreview struct {
	head, tail []byte
	tailNext   int
	bytes      int64
	newlines   int
}

func (p *mcpOutputPreview) WriteString(s string) (int, error) {
	if p.head == nil {
		p.head = make([]byte, 0, MaxOutputLength)
		p.tail = make([]byte, 0, MaxOutputLength)
	}
	n := len(s)
	p.bytes += int64(n)
	p.newlines += strings.Count(s, "\n")
	if len(p.head) < MaxOutputLength {
		take := min(len(s), MaxOutputLength-len(p.head))
		p.head = append(p.head, s[:take]...)
	}
	if len(s) >= MaxOutputLength {
		p.tail = append(p.tail[:0], s[len(s)-MaxOutputLength:]...)
		p.tailNext = 0
	} else {
		if len(p.tail) < MaxOutputLength {
			take := min(len(s), MaxOutputLength-len(p.tail))
			p.tail = append(p.tail, s[:take]...)
			s = s[take:]
		}
		if len(s) > 0 {
			take := min(len(s), MaxOutputLength-p.tailNext)
			copy(p.tail[p.tailNext:], s[:take])
			copy(p.tail, s[take:])
			p.tailNext = (p.tailNext + len(s)) % MaxOutputLength
		}
	}
	return n, nil
}

func (p *mcpOutputPreview) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		take := min(len(data), MaxOutputLength)
		_, _ = p.WriteString(string(data[:take]))
		data = data[take:]
	}
	return n, nil
}

func (p *mcpOutputPreview) text() string {
	if p.bytes <= MaxOutputLength {
		return string(p.head)
	}
	head, _ := stringext.TruncateAt(string(p.head), MaxOutputLength/2)
	tailBytes := make([]byte, len(p.tail))
	copied := copy(tailBytes, p.tail[p.tailNext:])
	copy(tailBytes[copied:], p.tail[:p.tailNext])
	tail, _ := stringext.TruncateEndAt(string(tailBytes), MaxOutputLength/2)
	lines := p.newlines - strings.Count(head, "\n") - strings.Count(tail, "\n") + 1
	return formatTruncatedOutput(head, tail, lines)
}

func (a *MCPOutputAccess) admit(ctx context.Context, server, tool, callID string, render func(io.Writer) error, isError bool) (string, error) {
	preview := &mcpOutputPreview{}
	if err := render(preview); err != nil {
		return "", err
	}
	if preview.bytes <= MaxOutputLength {
		return preview.text(), nil
	}
	owner := toolcore.GetSessionFromContext(ctx)
	if a == nil || a.Store == nil || !a.Allowed[tool] {
		return "", errors.New("RETENTION FAILED after MCP tool ran: output was not admitted; do not automatically retry the original side effect")
	}
	ref, err := a.Store.RetainMCPOutput(ctx, owner, tool, callID, isError, preview.bytes, render)
	if err != nil {
		return "", fmt.Errorf("RETENTION FAILED after MCP tool ran: full output was not retained; do not automatically retry the original side effect: %w", err)
	}
	uri := (&url.URL{Scheme: mcpOutputScheme, Host: ref}).String()
	return preview.text() + fmt.Sprintf("\n\n[Full MCP output retained: %d bytes. If read_mcp_resource is granted, read mcp_name=%q uri=%q; follow next_uri for byte pages. Retention does not grant tool access.]", preview.bytes, server, uri), nil
}

// ReadMCPArtifact adapts the root MCP output accessor to the dependency-light toolcore interface.
func (a *MCPOutputAccess) ReadMCPArtifact(ctx context.Context, server, uri, callID string) (fantasy.ToolResponse, bool) {
	return a.readArtifact(ctx, server, uri, callID)
}

// readArtifact is a reserved LOCAL URI dispatch. It never forwards malformed,
// forbidden or missing local artifacts to an untrusted MCP server.
func (a *MCPOutputAccess) readArtifact(ctx context.Context, server, rawURI, callID string) (fantasy.ToolResponse, bool) {
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, mcpOutputScheme) {
		if strings.HasPrefix(strings.ToLower(rawURI), mcpOutputScheme+":") {
			return fantasy.NewTextErrorResponse("invalid local MCP output URI"), true
		}
		return fantasy.ToolResponse{}, false
	}
	fail := func(text string) (fantasy.ToolResponse, bool) { return fantasy.NewTextErrorResponse(text), true }
	if a == nil || a.Store == nil || u.User != nil || u.Host == "" || u.Path != "" || u.Fragment != "" {
		return fail("local MCP output is unavailable or its URI is invalid")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) > 1 || len(query["offset"]) > 1 {
		return fail("invalid local MCP output byte page")
	}
	for key := range query {
		if key != "offset" {
			return fail("invalid local MCP output byte page")
		}
	}
	offset := int64(0)
	if value := query.Get("offset"); value != "" {
		offset, err = strconv.ParseInt(value, 10, 64)
		if err != nil || offset < 0 {
			return fail("invalid local MCP output byte offset")
		}
	}
	tool, sourceError, total, page, err := a.Store.ReadMCPOutput(ctx, toolcore.GetSessionFromContext(ctx), u.Host, offset, MaxOutputLength)
	if err != nil {
		return fail("local MCP output is unavailable for this session")
	}
	if !a.Allowed[tool] || !strings.HasPrefix(tool, "mcp_"+server+"_") {
		return fail("the original MCP source tool is not admitted")
	}
	if a.Permissions == nil {
		return fail("MCP source permission is unavailable")
	}
	// Approval of the resource read is not approval of a different source tool.
	sourceCtx := permission.WithHookApproval(ctx, "")
	request := permission.CreatePermissionRequest{
		SessionID: toolcore.GetSessionFromContext(ctx), ToolCallID: callID,
		ToolName: tool, Action: "execute", Path: a.WorkingDir,
		Description: "Read retained output of the admitted MCP source tool",
		Params:      map[string]string{"retained_output": u.Host},
	}
	if gate, ok := a.Permissions.(permission.RestrictedRunDispatchAuthorizer); ok {
		if restricted, allowed := gate.AuthorizeRestrictedDispatch(sourceCtx, request); restricted && !allowed {
			return toolcore.NewPermissionDeniedResponse(), true
		}
	} else if gate, ok := a.Permissions.(permission.RestrictedRunToolAuthorizer); ok {
		if restricted, allowed := gate.AuthorizeRestrictedTool(request); restricted && !allowed {
			return toolcore.NewPermissionDeniedResponse(), true
		}
	}
	allowed, err := a.Permissions.Request(sourceCtx, request)
	if err != nil || !allowed {
		return toolcore.NewPermissionDeniedResponse(), true
	}
	if len(page) > 0 && !utf8.RuneStart(page[0]) {
		return fail("local MCP output offset is not a UTF-8 boundary")
	}
	if offset+int64(len(page)) < total {
		for trim := 0; trim < utf8.UTFMax && len(page) > 0 && !utf8.Valid(page); trim++ {
			page = page[:len(page)-1]
		}
	}
	if !utf8.Valid(page) || (len(page) == 0 && offset < total) {
		return fail("local MCP output contains invalid UTF-8")
	}
	next := offset + int64(len(page))
	nextURI := ""
	if next < total {
		u.RawQuery = url.Values{"offset": {strconv.FormatInt(next, 10)}}.Encode()
		nextURI = u.String()
	}
	text := string(page) + fmt.Sprintf("\n\n[Retained output page: bytes %d..%d of %d; source_is_error=%t; next_uri=%q]", offset, next, total, sourceError, nextURI)
	return fantasy.WithResponseMetadata(fantasy.NewTextResponse(text), map[string]any{
		"output_ref": u.Host, "offset": offset, "next_offset": next,
		"total_bytes": total, "eof": next == total, "next_uri": nextURI, "source_is_error": sourceError,
	}), true
}

// Tool error contract: the three ways a tool can fail, and when to use
// each.
//
// A fantasy.AgentTool has three failure channels, and picking the wrong
// one is the difference between "the model corrects itself and carries
// on" and "the whole run dies on the spot":
//
//   1. Recoverable — `return fantasy.NewTextErrorResponse(msg), nil`.
//      The model sees the message as an ordinary tool result and can fix
//      its input next turn. Already in use: file-not-found (with
//      spelling suggestions) and path-is-a-directory in view.go, the
//      invalid todo status in todos.go (f51baaca), non-200 HTTP status
//      in fetch/download/sourcegraph, search errors in glob/grep.
//
//   2. Recoverable, turn-ending — a level-1 response with
//      `resp.StopTurn = true`. The turn ends cleanly: the session stays
//      alive, history stays intact, and the reason is visible to the
//      operator. Already in use: permission denials
//      (NewPermissionDeniedResponse directly below), the hook veto in
//      hooked_tool.go.
//
//   3. Fatal — `return fantasy.ToolResponse{}, err`. The whole run
//      dies; see below for the mechanism.
//
// The mechanism that makes level 3 catastrophic: in fantasy v0.25.2
// (agent.go), a non-nil error from a tool's Run makes executeSingleTool
// return its second value — named isCriticalError at the call site in
// executeTools — as true, and executeTools then does
// `return nil, errorResult.Error`, unwinding the agent loop then and
// there. The model never sees the message; the run simply ends. A
// response carrying IsError returns false there instead and is fed back
// to the model as an ordinary tool result it can react to. The two forms
// look nearly identical in Go — `return resp, nil` vs `return resp, err`
// is a reflex-level edit — which is exactly why this contract exists:
// do not "simplify" a response into a returned error, and do not add new
// level-3 sites for model-input failures.
//
// Choosing a level — the retry-invariance criterion. Return level 3 if
// and only if the failure is INVARIANT TO RETRY in this session: no
// input the model could send next, and no passage of time, would make
// the call succeed. A missing session ID is fatal — the next call fails
// identically, so continuing merely loops. A failed DB read or write is
// fatal for the same reason. An unresolvable DNS name is NOT fatal —
// the next call may succeed, and the model can equally pick a different
// URL. A malformed URL, a value outside the legal set, a path the OS
// rejects, a negative offset: all model input, all correctable, all
// level 1 or 2. This criterion is checkable by reading the code, unlike
// "could the model figure out its mistake", which would require
// modelling someone else's mind.
//
// Why the default is recoverable — the radius asymmetry. An error made
// recoverable by mistake costs one extra model turn. An error made fatal
// by mistake costs the entire session — potentially many minutes of work
// on a large prompt (a single mistyped todo status did exactly that, 42
// seconds into a 75k-character run; see f51baaca). When in doubt, return
// a response, not an error.
//
// The counter-argument, so this does not read one-sided: a fatal error
// reaches the OPERATOR — it surfaces through the run's JSON envelope and
// exit status, and cannot be ignored. A NewTextErrorResponse reaches the
// MODEL, which may swallow it and cheerfully continue, masking an
// infrastructure failure as ordinary tool chatter. Blanket-demoting
// every error to level 1 is therefore just as wrong as blanket-promoting
// to level 3. Level 2 exists for precisely this middle: end the turn,
// keep the session, make the refusal loud. Infrastructure that is broken
// for good within this session (missing session ID, unusable DB) stays
// at level 3 so a human finds out.
//
// error_contract_test.go enforces the model-input half of this contract.
// It names every tool that still returns a level-3 error for model input,
// so its failure output doubles as the outstanding work list.

// ghAvailable indicates whether the `gh` CLI is available on PATH.
var ghAvailable = func() bool {
	if testing.Testing() {
		return false
	}
	_, err := exec.LookPath("gh")
	return err == nil
}()

// toolDescriptionData is the common data structure for tool description templates.
type toolDescriptionData struct {
	GhAvailable bool
}

// renderToolDescription renders a tool description template with the given data.
func renderToolDescription(tmpl *template.Template) string {
	data := toolDescriptionData{
		GhAvailable: ghAvailable,
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		panic("failed to execute tool description template: " + err.Error())
	}
	return out.String()
}

// maxInlinedRefs bounds the expansion of references that fan out.
const maxInlinedRefs = 500

// inlineSchemaRefs replaces local $ref with their targets: only properties
// reach the provider, so $defs would be lost. The server schema is not changed.
func inlineSchemaRefs(props, root map[string]any) map[string]any {
	in := &refInliner{root: root, open: make(map[string]bool), budget: maxInlinedRefs}
	return in.named(props)
}

type refInliner struct {
	root   map[string]any
	open   map[string]bool
	budget int
}

// named walks a map whose keys are names, not schema keywords.
func (in *refInliner) named(schemas map[string]any) map[string]any {
	out := make(map[string]any, len(schemas))
	// Sorted: the budget must run out at the same place every time.
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		out[name] = in.schema(schemas[name])
	}
	return out
}

func (in *refInliner) schema(value any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = in.schema(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		ref, isRef := v["$ref"].(string)
		isRef = isRef && strings.HasPrefix(ref, "#/")
		if isRef {
			maps.Copy(out, in.target(ref))
		}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			item := v[key]
			switch key {
			case "$ref":
				if !isRef {
					out[key] = item
				}
			case "$defs", "definitions":
			case "default", "const", "enum", "examples":
				out[key] = item
			case "properties", "patternProperties":
				if named, ok := item.(map[string]any); ok {
					out[key] = in.named(named)
				} else {
					out[key] = item
				}
			default:
				out[key] = in.schema(item)
			}
		}
		return out
	default:
		return value
	}
}

// target expands one reference; recursive, missing and over-budget ones
// become a plain object.
func (in *refInliner) target(ref string) map[string]any {
	plain := map[string]any{"type": "object"}
	if in.open[ref] || in.budget <= 0 {
		return plain
	}
	var node any = in.root
	for _, part := range strings.Split(ref[len("#/"):], "/") {
		switch parent := node.(type) {
		case map[string]any:
			node = parent[strings.NewReplacer("~1", "/", "~0", "~").Replace(part)]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(parent) {
				return plain
			}
			node = parent[i]
		default:
			return plain
		}
	}
	if _, ok := node.(map[string]any); !ok {
		return plain
	}
	in.budget--
	in.open[ref] = true
	defer delete(in.open, ref)
	out, _ := in.schema(node).(map[string]any)
	return out
}
