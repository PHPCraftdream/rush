package wsconfig

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	wirePkg "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestLockedConfigHandlersRefuseWithoutMutation(t *testing.T) {
	// Legacy-JSON fixture test: it reads the raw bytes of the global config
	// at config.GlobalConfigData()'s literal legacy path to assert "no
	// mutation", which only has its old meaning with the gate off.
	restore := config.SetKtavAutoMigrateForTest(false)
	t.Cleanup(restore)

	cases := []struct {
		name string
		run  func(*app.App, *Client)
	}{
		{"debug", func(a *app.App, c *Client) {
			p, _ := json.Marshal(SetDebugPayload{Debug: true})
			handleSetDebug(a, c, WSMessage{ID: "x", Payload: p})
		}},
		{"context_add", func(a *app.App, c *Client) {
			p, _ := json.Marshal(AddContextPathPayload{Path: "added"})
			handleAddContextPath(a, c, WSMessage{ID: "x", Payload: p})
		}},
		{"context_remove", func(a *app.App, c *Client) {
			p, _ := json.Marshal(RemoveContextPathPayload{Path: "kept"})
			handleRemoveContextPath(a, c, WSMessage{ID: "x", Payload: p})
		}},
		{"theme", func(a *app.App, c *Client) {
			p, _ := json.Marshal(SetThemePayload{Theme: "dark"})
			handleSetTheme(a, c, WSMessage{ID: "x", Payload: p})
		}},
		{"keep_alive", func(a *app.App, c *Client) {
			p, _ := json.Marshal(SetKeepAlivePayload{Enabled: false})
			handleSetKeepAlive(a, c, WSMessage{ID: "x", Payload: p})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateAllGlobalConfigPaths(t)
			a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
			store := a.Store()
			config.SetProcessPassword("")
			t.Cleanup(func() { config.SetProcessPassword("") })
			require.NoError(t, store.SetConfigField(config.ScopeGlobal, "options.context_paths", []string{"kept"}))
			require.NoError(t, store.SetTheme(config.ScopeGlobal, "light"))
			require.NoError(t, store.LockSettings(config.ScopeGlobal, "locked"))
			path := config.GlobalConfigData()
			beforeDisk, err := os.ReadFile(path)
			require.NoError(t, err)
			beforeConfig, err := json.Marshal(store.Config())
			require.NoError(t, err)

			client := newTestClient()
			tc.run(a, client)
			var reply WSMessage
			select {
			case raw := <-client.SendChan():
				require.NoError(t, json.Unmarshal(raw, &reply))
			default:
				t.Fatal("handler did not reply")
			}
			require.Equal(t, EventError, reply.Type)
			require.Equal(t, "settings change is forbidden by the user (settings are locked). Do not try to change models or any other settings and do not look for a way around this; ask the user instead", reply.Error)
			select {
			case raw := <-client.Hub().BroadcastChan():
				t.Fatalf("unexpected broadcast: %s", raw)
			default:
			}
			select {
			case raw := <-client.SendChan():
				t.Fatalf("unexpected extra reply: %s", raw)
			default:
			}

			afterConfig, err := json.Marshal(store.Config())
			require.NoError(t, err)
			require.JSONEq(t, string(beforeConfig), string(afterConfig))
			afterDisk, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, beforeDisk, afterDisk)
		})
	}
}

// A stored password is verified again on every write. Fails if
// admitSettingsWrite trusts it.
func TestSettingsPasswordIsVerifiedOnEveryWrite(t *testing.T) {
	restore := config.SetKtavAutoMigrateForTest(false)
	t.Cleanup(restore)
	isolateAllGlobalConfigPaths(t)
	a := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	config.SetProcessPassword("")
	t.Cleanup(func() { config.SetProcessPassword("") })
	require.NoError(t, a.Store().LockSettings(config.ScopeGlobal, "locked"))
	client := newTestClient()
	write := WSMessage{ID: "x", Type: wirePkg.CmdSetDebug}

	client.SetSettingsPassword("stale")
	require.False(t, admitSettingsWrite(a, client, write))
	var reply WSMessage
	select {
	case raw := <-client.SendChan():
		require.NoError(t, json.Unmarshal(raw, &reply))
	default:
		t.Fatal("no refusal was sent")
	}
	require.Equal(t, wirePkg.SettingsPasswordWrong, gjson.GetBytes(reply.Payload, "code").String())

	client.SetSettingsPassword("locked")
	require.True(t, admitSettingsWrite(a, client, write))
}

// Every Dispatch command is a settings write or an open one, never both. Fails
// when a new case is added to neither map.
func TestEveryDispatchCommandIsClassified(t *testing.T) {
	values := map[string]string{}
	for _, name := range []string{"protocol.go", "snapshots.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", "wire", name), nil, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, ident := range spec.Names {
				if i >= len(spec.Values) || !strings.HasPrefix(ident.Name, "Cmd") {
					continue
				}
				if literal, ok := spec.Values[i].(*ast.BasicLit); ok {
					value, err := strconv.Unquote(literal.Value)
					require.NoError(t, err)
					values[ident.Name] = value
				}
			}
			return true
		})
	}
	dispatch, err := parser.ParseFile(token.NewFileSet(), "dispatch.go", nil, 0)
	require.NoError(t, err)
	cases := 0
	ast.Inspect(dispatch, func(n ast.Node) bool {
		clause, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		for _, expr := range clause.List {
			selector, ok := expr.(*ast.SelectorExpr)
			require.True(t, ok, "a case is not a wire command")
			command, ok := values[selector.Sel.Name]
			require.True(t, ok, selector.Sel.Name)
			require.NotEqual(t, settingsWrites[command], openCommands[command], command)
			cases++
		}
		return true
	})
	require.Equal(t, len(settingsWrites)+len(openCommands), cases, "a map entry has no case")
}
