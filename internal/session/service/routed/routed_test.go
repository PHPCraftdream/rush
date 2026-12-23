package routed_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// Where each method of the store-backed Service goes.
var (
	routedMethods = []string{
		"Get", "ListSubSessions", "GetCallTreeActivity", "GetCallTreeActivityBatch",
		"SubtreeBudget", "SubtreeSpent", "SubtreeUpdatedAt", "IsCancelRequested", "PeekInterruptInject",
		"HasOutstandingRunQueueEntriesForSession", "GetSessionRoleContract", "GetRootRoleContract",
		"GetAgentModelRole", "ResolveAgentDepth", "ResolveSavedAgentDepth",
		"LoadSessionExecutionRequirement", "HasSessionCredentialRequirement",
	}
	// Shared: no session id, a row id, pure, the broker, or lists (part E).
	sharedMethods = []string{
		"Create", "CreateWithOrigin", "GetLast", "List", "ListAll",
		"CreateAgentToolSessionID", "ParseAgentToolSessionID", "IsAgentToolSession",
		"DeleteInterruptInject", "RenewRunQueueLease", "AckRunQueueEntry", "NackRunQueueEntry",
		"NackRunQueueEntryNoAttemptPenalty", "TerminalFailRunQueueEntry", "ListPendingRunQueueEntries",
		"ListStaleLeasedRunQueueEntries", "CleanupExpiredLeases", "GetRunQueueEntry",
		"ListPendingOrphanOutboxEntries", "DrainOrphanOutboxEntry", "GetOrphanOutboxEntry",
		"RecordOrphanOutboxFailure", "WithAgentFinalizationAuthorities",
		"Subscribe", "Shutdown",
	}
	// Broker methods outside the Service interface; the wrapper has none of them.
	brokerMethods = []string{
		"Publish", "PublishMustDeliver", "SetMustDeliverTimeout",
		"GetSubscriberCount", "DropCount", "MustDeliverDropCount",
	}
	refusedMethods = []string{
		"CreateWithID", "CreateWithIDAndOrigin", "CreateTitleSession", "CreateTaskSession",
		"CreateTaskSessionWithAgentDepth", "ForkSession", "ForkSessionTx", "SetUsage", "SetSummaryAndUsage",
		"SetTodos", "IncrementCost", "IncrementCostIfUnderMax", "ResetCostBase", "UpdateModels",
		"UpdateWorkerReviewerModels", "UpdateReasoningEffort", "UpdateWorkerReviewerReasoningEffort",
		"UpdateSmartReasoningEffort", "UpdateFastReasoningEffort", "UpdateWorkerReasoningEffort",
		"UpdateReviewerReasoningEffort", "UpdateSystemPrompt", "Rename", "Delete", "RequestCancel",
		"ClearCancelRequest", "SetEndedReason", "SetBudget", "LowerAgentDepth", "BindAgentModelRole",
		"BindSessionRoleContract", "BindRootRoleContract", "StoreSessionExecutionRequirement",
		"DeleteSessionExecutionRequirement", "StoreSessionCredentialRequirement", "CreatePendingInject",
		"DrainPendingInjects", "ConsumeInterruptInjectAndEnqueue", "ReconcileInterruptInjectEnqueue",
		"EnqueueRunQueueEntry", "LeaseRunQueueEntry", "PurgeQueuedWorkForSession", "WriteToOrphanOutbox",
		"WithFinalizationTx", "BindAgentFinalization", "RestoreAgentFinalizationQueue",
		"PrepareAgentFinalizationQueue", "DeleteTree", "DeleteTreeGuarded",
	}
)

type fixture struct {
	shared   *sql.DB
	base     coresession.Service
	sessions coresession.Service
	messages message.Service
	written  message.Message
}

// newFixture holds session "resident" and its child only in a tree database.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Setenv(treestore.SwitchEnv, "1")
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	tree := treestore.OpenForLayout(ctx, dataDir, "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })

	q := db.New(conn)
	f := &fixture{shared: conn}
	f.base = coresession.NewServiceWithWorkspace(q, conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
	f.sessions = routed.Wrap(f.base, tree)
	f.messages = message.Routed(message.NewService(q), tree, conn, conn)

	require.NoError(t, tree.Create(ctx, "resident"))
	require.NoError(t, tree.AddChild(ctx, "child", "resident"))
	conns, err := tree.Open(ctx, "resident")
	require.NoError(t, err)
	defer func() { require.NoError(t, tree.Release("resident")) }()
	inTree := coresession.NewService(db.New(conns.Write), conns.Write)
	_, err = inTree.CreateWithID(ctx, "resident", "tree title")
	require.NoError(t, err)
	_, err = inTree.CreateTaskSession(ctx, "child", "resident", "child title")
	require.NoError(t, err)
	_, err = inTree.IncrementCost(ctx, "resident", 2)
	require.NoError(t, err)
	f.written, err = message.NewService(db.New(conns.Write)).Create(ctx, "resident", message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "in the tree"}},
	})
	require.NoError(t, err)

	registry, err := migrater.OpenWriter(ctx, filepath.Join(dataDir, "trees", "tree_registry.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, registry.Close()) }()
	_, err = registry.ExecContext(ctx, `UPDATE trees SET residency = ? WHERE tree_id = 'resident'`, treestore.ResidencyTree)
	require.NoError(t, err)
	return f
}

// arguments names "resident" in every place a method takes a session id.
func arguments(method reflect.Type) []reflect.Value {
	var out []reflect.Value
	count := method.NumIn()
	if method.IsVariadic() {
		count--
	}
	for i := range count {
		in := method.In(i)
		value := reflect.New(in).Elem()
		switch {
		case in == reflect.TypeFor[context.Context]():
			value.Set(reflect.ValueOf(context.Background()))
		case in.Kind() == reflect.String:
			value.SetString("resident")
		case in.Kind() == reflect.Float64:
			value.SetFloat(1)
		case in.Kind() == reflect.Slice && in.Elem().Kind() == reflect.String:
			value.Set(reflect.ValueOf([]string{"resident"}))
		case in.Kind() == reflect.Struct:
			if field := value.FieldByName("SessionID"); field.IsValid() {
				field.SetString("resident")
			}
		}
		out = append(out, value)
	}
	return out
}

// Fails when the Service gains a method that no list names, or when the wrapper
// inherits a routed or refused one instead of overriding it.
func TestEveryMethodIsClassified(t *testing.T) {
	f := newFixture(t)
	require.IsType(t, &routed.Service{}, f.sessions)
	base, wrapper := reflect.TypeOf(f.base), reflect.TypeOf(f.sessions)
	listed := slices.Concat(routedMethods, sharedMethods, refusedMethods)
	for i := range base.NumMethod() {
		name := base.Method(i).Name
		if slices.Contains(brokerMethods, name) {
			continue
		}
		require.Contains(t, listed, name, "classify the new method and override it unless it is shared")
		_, ok := wrapper.MethodByName(name)
		require.True(t, ok, "the wrapper lost %s", name)
	}
	for _, name := range slices.Concat(routedMethods, refusedMethods) {
		method, ok := wrapper.MethodByName(name)
		require.True(t, ok, name)
		pc := method.Func.Pointer()
		file, _ := runtime.FuncForPC(pc).FileLine(pc)
		require.NotEqual(t, "<autogenerated>", file, "%s is inherited from the shared store", name)
	}
}

// Fails if any refused method drops its refuse call.
func TestTreeSessionWritesAreRefused(t *testing.T) {
	f := newFixture(t)
	for _, name := range refusedMethods {
		method := reflect.ValueOf(f.sessions).MethodByName(name)
		results := method.Call(arguments(method.Type()))
		err, _ := results[len(results)-1].Interface().(error)
		require.ErrorIs(t, err, treestore.ErrNotRouted, name)
	}
	var rows int
	require.NoError(t, f.shared.QueryRowContext(context.Background(),
		`SELECT (SELECT COUNT(*) FROM sessions) + (SELECT COUNT(*) FROM messages)`).Scan(&rows))
	require.Zero(t, rows)
}

// Fails if on() returns the shared store for a tree session.
func TestTreeSessionReadsComeFromTheTree(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, name := range routedMethods {
		method := reflect.ValueOf(f.sessions).MethodByName(name)
		results := method.Call(arguments(method.Type()))
		err, _ := results[len(results)-1].Interface().(error)
		require.NoError(t, err, name)
	}
	got, err := f.sessions.Get(ctx, "resident")
	require.NoError(t, err)
	require.Equal(t, "tree title", got.Title)
	children, err := f.sessions.ListSubSessions(ctx, "resident")
	require.NoError(t, err)
	require.Len(t, children, 1)
	spent, err := f.sessions.SubtreeSpent(ctx, "resident")
	require.NoError(t, err)
	require.InDelta(t, 2, spent, 1e-9)
	activity, err := f.sessions.GetCallTreeActivityBatch(ctx, []string{"resident", "unknown"})
	require.NoError(t, err)
	require.Contains(t, activity, "resident")
}

// Each block fails if that message method skips on().
func TestTreeSessionMessagesAreReadFromTheTree(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	got, err := f.messages.Get(ctx, "resident", f.written.ID)
	require.NoError(t, err)
	require.Equal(t, f.written.ID, got.ID)
	all, err := f.messages.List(ctx, "resident")
	require.NoError(t, err)
	require.Len(t, all, 1)
	page, err := f.messages.ListPaginated(ctx, "resident", 10, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	count, err := f.messages.Count(ctx, "resident")
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	window, total, err := f.messages.ListPaginatedSnapshot(ctx, "resident", 10, 0)
	require.NoError(t, err)
	require.Len(t, window, 1)
	require.EqualValues(t, 1, total)
	users, err := f.messages.ListUserMessages(ctx, "resident")
	require.NoError(t, err)
	require.Len(t, users, 1)
	usage, err := f.messages.UsageBySession(ctx, "resident")
	require.NoError(t, err)
	require.Zero(t, usage.MissingUsage) // the only message is a user's
}

// Each call fails if that message write drops its refusal.
func TestTreeSessionMessageWritesAreRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id := f.written.ID
	_, err := f.messages.Create(ctx, "resident", message.CreateMessageParams{Role: message.User})
	require.ErrorIs(t, err, treestore.ErrNotRouted)
	require.ErrorIs(t, f.messages.Update(ctx, f.written), treestore.ErrNotRouted)
	require.ErrorIs(t, f.messages.Delete(ctx, "resident", id), treestore.ErrNotRouted)
	require.ErrorIs(t, f.messages.ForceDelete(ctx, "resident", id), treestore.ErrNotRouted)
	require.ErrorIs(t, f.messages.DeleteSessionMessages(ctx, "resident"), treestore.ErrNotRouted)
	require.ErrorIs(t, f.messages.SetPinned(ctx, "resident", id, true), treestore.ErrNotRouted)
	require.ErrorIs(t, f.messages.SetUsage(ctx, "resident", id, message.TokenUsage{TotalTokens: 1}), treestore.ErrNotRouted)
	_, err = f.messages.StampInterruptedAssistantIfStillLast(ctx, "resident", f.written)
	require.ErrorIs(t, err, treestore.ErrNotRouted)

	tx, err := f.shared.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	_, err = f.messages.CreateTx(ctx, tx, "resident", message.CreateMessageParams{Role: message.User})
	require.ErrorIs(t, err, treestore.ErrNotRouted)
	_, err = f.messages.UpdateTx(ctx, tx, f.written)
	require.ErrorIs(t, err, treestore.ErrNotRouted)
	_, _, err = f.messages.DeleteTx(ctx, tx, "resident", []string{id})
	require.ErrorIs(t, err, treestore.ErrNotRouted)
}

// Fails if Wrap or Routed install themselves without the switch.
func TestSwitchOffInstallsNothing(t *testing.T) {
	ctx := context.Background()
	t.Setenv(treestore.SwitchEnv, "")
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.ReleaseConn(conn)) }()
	tree := treestore.OpenForLayout(ctx, dataDir, "per_tree")
	require.NotNil(t, tree)
	defer func() { require.NoError(t, tree.Close()) }()
	base := coresession.NewService(db.New(conn), conn)
	require.Same(t, base, routed.Wrap(base, tree))
}
