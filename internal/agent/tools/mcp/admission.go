package mcp

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
)

// serverAdmission pins one owner generation and one server epoch. Its init
// reference is held until the candidate or operation has completely exited,
// allowing Owner.Close to fence all late work before registry reset.
type serverAdmission struct {
	owner               *Owner
	generation          uint64
	epoch               uint64
	cfg                 *config.ConfigStore
	mcpAdmission        config.MCPAdmissionSnapshot
	configIdentity      config.MCPConfig
	hasConfigIdentity   bool
	mcpRevision         uint64
	resolverRevision    uint64
	name                string
	guardName           string
	guardEpoch          uint64
	ctx                 context.Context
	cancel              context.CancelFunc
	stop                func()
	once                *sync.Once
	serverCancelToken   uint64
	stateToken          uint64
	committed           bool
	candidate           bool
	promoted            bool
	suppressState       bool
	suppressUntilCommit bool
	committedName       string
	committedEpoch      uint64
	prepared            *preparedClient
	publishedSession    *ClientSession
	mutationResult      *config.MCPMutationResult
	deferDone           bool
	publishingPrepared  bool
}

func (a *serverAdmission) done() {
	if a == nil || a.owner == nil {
		return
	}
	lifecycleMu.Lock()
	// A prepared Add candidate owns its admission through the durable commit.
	// Initializer adapters are allowed to call done themselves, so keep that
	// call harmless while the candidate is still staged for publication.
	if a.deferDone && a.prepared != nil && !a.committed {
		lifecycleMu.Unlock()
		return
	}
	lifecycleMu.Unlock()
	if a.once != nil {
		a.once.Do(a.owner.endInit)
	}
	if a.stop != nil {
		a.stop()
	}
	lifecycleMu.Lock()
	if a.serverCancelToken != 0 {
		a.owner.discardDeferredRefreshesLocked(a.serverCancelToken)
	}
	if a.serverCancelToken != 0 {
		if current, ok := a.owner.serverCancels[a.name]; ok {
			if registered, ok := current[a.serverCancelToken]; ok && registered.token == a.serverCancelToken {
				delete(current, a.serverCancelToken)
				if len(current) == 0 {
					delete(a.owner.serverCancels, a.name)
				}
			}
		}
	}
	lifecycleMu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *serverAdmission) valid() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	lifecycleMu.Lock()
	valid := a.validLocked()
	lifecycleMu.Unlock()
	return valid
}

func (a *serverAdmission) notificationsValid() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	lifecycleMu.Lock()
	valid := a.notificationsValidLocked()
	lifecycleMu.Unlock()
	return valid
}

func (a *serverAdmission) notificationsValidLocked() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	if a.suppressUntilCommit && !a.committed {
		return a.candidateValidLocked()
	}
	return a.validLocked()
}

// bindGuardLocked adds the destination identity to a replacement candidate.
// lifecycleMu must be held by the caller.
func (a *serverAdmission) bindGuardLocked(name string) bool {
	if a == nil || a.owner == nil || a.cfg == nil || name == "" || name == a.name {
		return true
	}
	if _, uncertain := a.cfg.MCPUncertaintyVersion(name); uncertain {
		return false
	}
	a.guardName = name
	a.guardEpoch = a.owner.serverEpochs[name]
	return true
}

// replacementValidLocked checks both identities before the durable replacement
// is published. It does not require the old config to remain present after the
// durable rename has committed.
func (a *serverAdmission) replacementValidLocked() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	if owner != a.owner && !a.owner.standalone || a.owner.closing || a.owner.generation != a.generation ||
		!a.replacementNamesValidLocked() || !a.sourceConfigValidLocked() {
		return false
	}
	return true
}

func (a *serverAdmission) sourceConfigValidLocked() bool {
	if a == nil || a.cfg == nil || !a.hasConfigIdentity {
		return true
	}
	snapshot := a.cfg.SnapshotMCPAdmission(a.name)
	return snapshot.Exists &&
		(a.mcpRevision == 0 || snapshot.MCPRevision == a.mcpRevision) &&
		(a.resolverRevision == 0 || snapshot.ResolverRevision == a.resolverRevision) &&
		reflect.DeepEqual(snapshot.MCPConfig, a.configIdentity)
}

func (a *serverAdmission) replacementNamesValidLocked() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	if a.owner.serverEpochs[a.name] != a.epoch {
		return false
	}
	if _, uncertain := a.cfg.MCPUncertaintyVersion(a.name); uncertain {
		return false
	}
	if a.guardName != "" && (a.owner.serverEpochs[a.guardName] != a.guardEpoch) {
		return false
	}
	if a.guardName != "" {
		if _, uncertain := a.cfg.MCPUncertaintyVersion(a.guardName); uncertain {
			return false
		}
	}
	return true
}

// candidateValidLocked validates a replacement candidate without consulting
// the durable config. The durable replacement may already have committed and
// removed the old name while runtime publication is still waiting on the
// lifecycle lock. lifecycleMu must be held by the caller.
func (a *serverAdmission) candidateValidLocked() bool {
	_, uncertain := a.cfg.MCPUncertaintyVersion(a.name)
	if a.guardName != "" {
		if a.owner.serverEpochs[a.guardName] != a.guardEpoch {
			return false
		}
		if _, guardUncertain := a.cfg.MCPUncertaintyVersion(a.guardName); guardUncertain {
			return false
		}
	}
	if a.hasConfigIdentity {
		snapshot := a.cfg.SnapshotMCPAdmission(a.name)
		if a.mcpRevision != 0 && snapshot.MCPRevision != a.mcpRevision ||
			a.resolverRevision != 0 && snapshot.ResolverRevision != a.resolverRevision {
			return false
		}
		current, exists := snapshot.MCPConfig, snapshot.Exists
		if !exists || current.Disabled || !reflect.DeepEqual(current, a.configIdentity) {
			return false
		}
	}
	return (a.promoted || a.ctx == nil || a.ctx.Err() == nil) && (a.owner.standalone || owner == a.owner) &&
		!a.owner.closing && a.owner.generation == a.generation &&
		a.owner.serverEpochs[a.name] == a.epoch && !uncertain
}

func (a *serverAdmission) validLocked() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	if !a.committed {
		return a.candidateValidLocked()
	}
	return a.committedValidLocked()
}

func (a *serverAdmission) configSnapshotStaleLocked() bool {
	if a == nil || a.cfg == nil || a.mcpAdmission.Config == nil {
		return false
	}
	current := a.cfg.SnapshotMCPAdmission(a.name)
	return current.Exists != a.mcpAdmission.Exists ||
		current.MCPRevision != a.mcpAdmission.MCPRevision ||
		current.ResolverRevision != a.mcpAdmission.ResolverRevision ||
		current.HasMCPInput != a.mcpAdmission.HasMCPInput ||
		current.HasMCPInput && current.MCPInput != a.mcpAdmission.MCPInput ||
		current.Exists && !reflect.DeepEqual(current.MCPConfig, a.mcpAdmission.MCPConfig)
}

func (a *serverAdmission) committedValidLocked() bool {
	if a == nil || a.owner == nil || a.cfg == nil {
		return true
	}
	admissionName := a.name
	admissionEpoch := a.epoch
	if a.committedName != "" {
		admissionName = a.committedName
		admissionEpoch = a.committedEpoch
	}
	valid := (a.owner.standalone || owner == a.owner) && !a.owner.closing &&
		a.owner.generation == a.generation &&
		a.owner.serverEpochs[admissionName] == admissionEpoch
	if !valid {
		return false
	}
	if _, uncertain := a.cfg.MCPUncertaintyVersion(admissionName); uncertain {
		return false
	}
	mcpConfig, exists := a.cfg.MCPConfig(admissionName)
	if !exists {
		return false
	}
	if a.publishedSession != nil {
		currentSession, sessionExists := sessions.Get(admissionName)
		if !sessionExists || currentSession != a.publishedSession {
			return false
		}
	}
	if a.hasConfigIdentity && !mcpConnectionConfigEqual(a.configIdentity, mcpConfig) {
		return false
	}
	return !mcpConfig.Disabled
}

func mcpConnectionConfigEqual(a, b config.MCPConfig) bool {
	return a.Type == b.Type && a.Command == b.Command &&
		reflect.DeepEqual(a.Env, b.Env) && reflect.DeepEqual(a.Args, b.Args) &&
		a.URL == b.URL && reflect.DeepEqual(a.Headers, b.Headers)
}

func (o *Owner) admitServer(ctx context.Context, cfg *config.ConfigStore, name string, bump bool) (serverAdmission, error) {
	return o.admitServerWithConfig(ctx, cfg, name, config.MCPConfig{}, false, bump)
}

func (o *Owner) admitServerForConfig(ctx context.Context, cfg *config.ConfigStore, name string, mcpConfig config.MCPConfig, bump bool) (serverAdmission, error) {
	admission, err := o.admitServerWithConfig(ctx, cfg, name, mcpConfig, true, bump)
	if err == nil {
		admission.candidate = true
	}
	return admission, err
}

func (o *Owner) admitServerWithConfig(ctx context.Context, cfg *config.ConfigStore, name string, mcpConfig config.MCPConfig, pinConfig, bump bool) (serverAdmission, error) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if !o.isCurrentLocked() {
		return serverAdmission{}, ErrOwnerBusy
	}
	if o.config != nil && o.config != cfg {
		return serverAdmission{}, ErrMCPConfigStoreBusy
	}
	if _, uncertain := cfg.MCPUncertaintyVersion(name); uncertain {
		return serverAdmission{}, ErrMCPConfigUncertain
	}
	if bump {
		for _, registered := range o.serverCancels[name] {
			registered.cancel()
		}
		delete(o.serverCancels, name)
		o.serverEpochs[name]++
	}
	var operationCtx context.Context
	var cancel context.CancelFunc
	var stop func()
	var serverCancelToken uint64
	if bump {
		operationCtx, cancel = context.WithCancel(ctx)
		stopFunc := context.AfterFunc(o.lifecycleCtx, cancel)
		stop = func() { _ = stopFunc() }
		if o.serverCancels[name] == nil {
			o.serverCancels[name] = make(map[uint64]serverCancel)
		}
		o.nextCancelToken++
		serverCancelToken = o.nextCancelToken
		o.serverCancels[name][serverCancelToken] = serverCancel{cancel: cancel, token: serverCancelToken}
	} else {
		operationCtx = ctx
	}
	admissionSnapshot := cfg.SnapshotMCPAdmission(name)
	admission := serverAdmission{
		owner:             o,
		generation:        o.generation,
		epoch:             o.serverEpochs[name],
		cfg:               cfg,
		mcpAdmission:      admissionSnapshot,
		configIdentity:    mcpConfig,
		hasConfigIdentity: pinConfig,
		mcpRevision:       admissionSnapshot.MCPRevision,
		resolverRevision:  admissionSnapshot.ResolverRevision,
		name:              name,
		once:              new(sync.Once),
		ctx:               operationCtx,
		cancel:            cancel,
		stop:              stop,
		serverCancelToken: serverCancelToken,
		stateToken:        serverCancelToken,
	}
	o.initCount++
	o.initWG.Add(1)
	return admission, nil
}

// admitReplacementCandidate registers a cancellable candidate against the
// source server without changing its epoch. A failed replacement can then
// remove only this token, leaving the published session's admission and
// notification callbacks fully valid.
func (o *Owner) admitReplacementCandidate(ctx context.Context, cfg *config.ConfigStore, name string) (serverAdmission, error) {
	admission, err := o.admitReplacementCandidateWithSnapshot(ctx, cfg, name, cfg.SnapshotMCPAdmission(name))
	if err == nil {
		admission.hasConfigIdentity = false
	}
	return admission, err
}

func (o *Owner) admitReplacementCandidateWithSnapshot(
	ctx context.Context,
	cfg *config.ConfigStore,
	name string,
	snapshot config.MCPAdmissionSnapshot,
) (serverAdmission, error) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if !o.isCurrentLocked() {
		return serverAdmission{}, ErrOwnerBusy
	}
	if o.config != nil && o.config != cfg {
		return serverAdmission{}, ErrMCPConfigStoreBusy
	}
	if _, uncertain := cfg.MCPUncertaintyVersion(name); uncertain {
		return serverAdmission{}, ErrMCPConfigUncertain
	}
	operationCtx, cancel := context.WithCancel(ctx)
	stopFunc := context.AfterFunc(o.lifecycleCtx, cancel)
	if o.serverCancels[name] == nil {
		o.serverCancels[name] = make(map[uint64]serverCancel)
	}
	o.nextCancelToken++
	token := o.nextCancelToken
	o.serverCancels[name][token] = serverCancel{cancel: cancel, token: token}
	admission := serverAdmission{
		owner:             o,
		generation:        o.generation,
		epoch:             o.serverEpochs[name],
		cfg:               cfg,
		mcpAdmission:      snapshot,
		configIdentity:    snapshot.MCPConfig,
		hasConfigIdentity: snapshot.Exists,
		mcpRevision:       snapshot.MCPRevision,
		resolverRevision:  snapshot.ResolverRevision,
		name:              name,
		once:              new(sync.Once),
		ctx:               operationCtx,
		cancel:            cancel,
		stop:              func() { _ = stopFunc() },
		serverCancelToken: token,
		stateToken:        token,
		candidate:         true,
	}
	o.initCount++
	o.initWG.Add(1)
	return admission, nil
}

// markPendingGlobalAdd records the one AddServer transaction whose in-memory
// definition is intentionally destined for the global config but has not
// reached disk yet. Full initialization, replacement, renewal, and refresh
// admissions never call this method and therefore can never authorize a global
// fallback.
func (o *Owner) markPendingGlobalAdd(admission *serverAdmission, cfg *config.ConfigStore, mcpCfg config.MCPConfig) (*addTransaction, bool) {
	if admission == nil || admission.serverCancelToken == 0 {
		return nil, false
	}
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if admission.owner != o || admission.name == "" || !o.isCurrentLocked() {
		return nil, false
	}
	registered, ok := o.serverCancels[admission.name][admission.serverCancelToken]
	if !ok || registered.token != admission.serverCancelToken {
		return nil, false
	}
	transaction := &addTransaction{
		name:      admission.name,
		cfg:       cfg,
		mcpConfig: mcpCfg,
		token:     admission.serverCancelToken,
		done:      make(chan struct{}),
	}
	o.pendingGlobalAdds[admission.name] = transaction
	return transaction, true
}

// completePendingGlobalAdd removes only the exact transaction and closes its
// completion signal. A newer same-name Add may already own the map entry.
func (o *Owner) completePendingGlobalAdd(transaction *addTransaction) {
	if transaction == nil {
		return
	}
	transaction.once.Do(func() {
		lifecycleMu.Lock()
		if current := o.pendingGlobalAdds[transaction.name]; current == transaction && current.token == transaction.token {
			delete(o.pendingGlobalAdds, transaction.name)
		}
		lifecycleMu.Unlock()
		close(transaction.done)
	})
}

func (o *Owner) pendingGlobalAdd(name string, cfg *config.ConfigStore) *addTransaction {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	transaction := o.pendingGlobalAdds[name]
	if transaction == nil || transaction.cfg != cfg || transaction.token == 0 {
		return nil
	}
	return transaction
}

func pendingGlobalAddFor(cfg *config.ConfigStore, name string) *addTransaction {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if owner == nil {
		return nil
	}
	transaction := owner.pendingGlobalAdds[name]
	if transaction == nil || transaction.cfg != cfg || transaction.token == 0 {
		return nil
	}
	return transaction
}

// snapshotServerAdmission captures the lifecycle and configuration fence for
// an operation. The caller owns the separate init reference used to keep the
// owner alive while the operation runs.
func (o *Owner) snapshotServerAdmission(_ context.Context, cfg *config.ConfigStore, name string) (serverAdmission, error) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if !o.isCurrentLocked() {
		return serverAdmission{}, ErrOwnerBusy
	}
	if o.config != nil && o.config != cfg {
		return serverAdmission{}, ErrMCPConfigStoreBusy
	}
	if _, uncertain := cfg.MCPUncertaintyVersion(name); uncertain {
		return serverAdmission{}, ErrMCPConfigUncertain
	}
	operationCtx, cancel := context.WithCancel(o.lifecycleCtx)
	if o.serverCancels[name] == nil {
		o.serverCancels[name] = make(map[uint64]serverCancel)
	}
	o.nextCancelToken++
	token := o.nextCancelToken
	o.serverCancels[name][token] = serverCancel{cancel: cancel, token: token}
	admissionSnapshot := cfg.SnapshotMCPAdmission(name)
	return serverAdmission{
		owner:             o,
		generation:        o.generation,
		epoch:             o.serverEpochs[name],
		cfg:               cfg,
		mcpAdmission:      admissionSnapshot,
		mcpRevision:       admissionSnapshot.MCPRevision,
		resolverRevision:  admissionSnapshot.ResolverRevision,
		name:              name,
		ctx:               operationCtx,
		cancel:            cancel,
		serverCancelToken: token,
		stateToken:        token,
	}, nil
}

func (o *Owner) invalidateServer(name string) {
	lifecycleMu.Lock()
	cancels := o.invalidateServerLocked(name)
	lifecycleMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (o *Owner) invalidateServerLocked(name string) []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(o.serverCancels[name]))
	for _, registered := range o.serverCancels[name] {
		cancels = append(cancels, registered.cancel)
	}
	delete(o.serverCancels, name)
	o.serverEpochs[name]++
	return cancels
}

// cancelServerCandidates promptly aborts admitted initialization and
// replacement work without changing the published server epoch. The caller
// performs the epoch bump only after its own durable mutation succeeds.
func (o *Owner) cancelServerCandidates(name string) {
	lifecycleMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(o.serverCancels[name]))
	for _, registered := range o.serverCancels[name] {
		cancels = append(cancels, registered.cancel)
	}
	lifecycleMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// ErrMCPConfigUncertain reports that a committed config mutation has not yet
// been reconciled with a successful disk reload.
var ErrMCPConfigUncertain = errors.New("mcp: config mutation outcome is uncertain")

func (o *Owner) isUncertain(cfg *config.ConfigStore, name string) bool {
	if cfg == nil {
		return false
	}
	_, uncertain := cfg.MCPUncertaintyVersion(name)
	return uncertain
}

type uncertaintyReloadToken struct {
	owner    *Owner
	cfg      *config.ConfigStore
	versions map[string]uint64
}

func (o *Owner) captureUncertainty(cfg *config.ConfigStore, names ...string) (*uncertaintyReloadToken, bool) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if !o.isCurrentLocked() || cfg == nil {
		return nil, false
	}
	versions := cfg.MCPUncertaintyVersions(names...)
	if len(versions) == 0 {
		return nil, false
	}
	return &uncertaintyReloadToken{owner: o, cfg: cfg, versions: versions}, true
}

// reloadWithUncertaintyToken performs the disk read outside lifecycleMu and
// every server lease. MCP admission includes the resolver and source identity
// from the store-wide snapshot, so a targeted read cannot safely clear a
// fence. Reload errors therefore remain fail-closed. The version check
// prevents a new fence raised while the disk read was in flight from being
// cleared accidentally.
func reloadWithUncertaintyToken(ctx context.Context, token *uncertaintyReloadToken) error {
	if token == nil || token.owner == nil || token.cfg == nil {
		return ErrMCPConfigUncertain
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := token.cfg.ReloadFromDisk(ctx); err != nil {
		return err
	}
	if mcpReloadAfterSuccessHook != nil {
		mcpReloadAfterSuccessHook()
	}
	for name := range token.versions {
		if _, ok := token.cfg.MCPUncertaintyVersion(name); ok {
			return ErrMCPConfigUncertain
		}
	}
	token.owner.reconcilePublishedSessions(token.cfg)
	return nil
}

// reconcileUncertainty reloads the consuming store only when this owner has
// an uncertainty fence for name. The reload is deliberately outside
// lifecycleMu and every server lease.
func (o *Owner) reconcileUncertainty(ctx context.Context, cfg *config.ConfigStore, name string) error {
	token, uncertain := o.captureUncertainty(cfg, name)
	if !uncertain {
		return nil
	}
	return reloadWithUncertaintyToken(ctx, token)
}

// reconcileAllUncertainty performs one reload for a full initialization when
// any server is fenced. Each captured fence is cleared only if it survived
// unchanged through the successful reload.
func (o *Owner) reconcileAllUncertainty(ctx context.Context, cfg *config.ConfigStore) error {
	token, uncertain := o.captureUncertainty(cfg)
	if !uncertain {
		return nil
	}
	return reloadWithUncertaintyToken(ctx, token)
}

// ReloadAndReconcileMCPConfig owns the reload boundary. It captures the
// current owner's uncertainty versions before reading disk and clears only
// versions unchanged by the time the successful reload is finalized.
func ReloadAndReconcileMCPConfig(ctx context.Context, cfg *config.ConfigStore) error {
	if cfg == nil {
		return errors.New("mcp: nil config store")
	}
	lifecycleMu.Lock()
	current := owner
	lifecycleMu.Unlock()
	var token *uncertaintyReloadToken
	if current != nil {
		captured, _ := current.captureUncertainty(cfg)
		token = captured
	}
	if token == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := cfg.ReloadFromDisk(ctx); err != nil {
			return err
		}
		if current != nil {
			current.reconcilePublishedSessions(cfg)
		}
		return nil
	}
	return reloadWithUncertaintyToken(ctx, token)
}

// ReloadAndReconcileMCPConfig owns the reload boundary. It captures the
// current owner's uncertainty versions before reading disk and clears only
// versions unchanged by the time the successful reload is finalized.
// A nil receiver resolves the process-current owner exactly like the
// package-level ReloadAndReconcileMCPConfig function, so callers holding an
// optional owner can call the method unconditionally.
func (o *Owner) ReloadAndReconcileMCPConfig(ctx context.Context, cfg *config.ConfigStore) error {
	if o == nil {
		return ReloadAndReconcileMCPConfig(ctx, cfg)
	}
	if cfg == nil {
		return errors.New("mcp: nil config store")
	}
	var token *uncertaintyReloadToken
	captured, _ := o.captureUncertainty(cfg)
	token = captured
	if token == nil {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := cfg.ReloadFromDisk(ctx); err != nil {
			return err
		}
		o.reconcilePublishedSessions(cfg)
		return nil
	}
	return reloadWithUncertaintyToken(ctx, token)
}

// reconcilePublishedSessions fences connections whose committed transport no
// longer matches the effective enabled MCP definition after a reload.
func (o *Owner) reconcilePublishedSessions(cfg *config.ConfigStore) {
	if o == nil || cfg == nil {
		return
	}
	type sessionCandidate struct {
		name      string
		admission *serverAdmission
		session   *ClientSession
	}
	type retiredSession struct {
		name    string
		session *ClientSession
		cancels []context.CancelFunc
	}
	var candidates []sessionCandidate
	var retired []retiredSession
	lifecycleMu.Lock()
	if owner != o && !o.standalone || o.closing {
		lifecycleMu.Unlock()
		return
	}
	for name, admission := range o.committedAdmissions {
		if admission == nil || admission.cfg != cfg || admission.committedValidLocked() || admission.publishedSession == nil {
			continue
		}
		candidates = append(candidates, sessionCandidate{
			name: name, admission: admission, session: admission.publishedSession,
		})
	}
	lifecycleMu.Unlock()
	slices.SortFunc(candidates, func(a, b sessionCandidate) int {
		return strings.Compare(a.name, b.name)
	})
	for _, candidate := range candidates {
		lease := serverLeaseFor(candidate.name)
		lease.Lock()
		lifecycleMu.Lock()
		if owner != o && !o.standalone || o.closing || o.committedAdmissions[candidate.name] != candidate.admission {
			lifecycleMu.Unlock()
			lease.Unlock()
			continue
		}
		cancels, session, invalidated := o.detachInvalidCommittedSessionLocked(candidate.name, candidate.session, cfg)
		lifecycleMu.Unlock()
		lease.Unlock()
		if !invalidated {
			continue
		}
		retired = append(retired, retiredSession{name: candidate.name, session: session, cancels: cancels})
	}
	for _, item := range retired {
		for _, cancel := range item.cancels {
			cancel()
		}
		retireMCPClient(item.name, item.session)
		publishStateEvent(item.name, StateDisabled, nil, Counts{})
	}
}

// fenceMCPRuntime closes the runtime side of a mutation whose durable result
// cannot be read back. It deliberately does not infer a config value or start
// a fallback: a later reload must reconcile the unknown disk state first.
func fenceMCPRuntime(o *Owner, name string) {
	if o == nil {
		return
	}
	lifecycleMu.Lock()
	cfg := o.config
	lifecycleMu.Unlock()
	fenceMCPRuntimeForConfig(o, cfg, name)
}

func fenceMCPRuntimeForConfig(o *Owner, cfg *config.ConfigStore, name string) {
	lease := serverLeaseFor(name)
	lease.Lock()
	detached := fenceMCPRuntimeLocked(o, cfg, name)
	lease.Unlock()
	retireMCPClient(name, detached)
}

// fenceMCPRuntimeLocked detaches all published runtime state while the
// caller holds the server write lease. The caller retires and closes the
// returned session after the lease is released.

func fenceMCPRuntimeLocked(o *Owner, cfg *config.ConfigStore, name string) *ClientSession {
	if o != nil && cfg != nil {
		lifecycleMu.Lock()
		cfg.MarkMCPUncertain(name)
		cancels := o.invalidateServerLocked(name)
		lifecycleMu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
	}
	detached := detachSessionLocked(name)
	clearAdvertised(name)
	updateState(name, StateDisabled, nil, nil, Counts{})
	return detached
}

func commitOutcomeNeedsRuntimeFence(outcome *config.CommitOutcome) bool {
	return outcome != nil && (outcome.MaybeCommitted || (outcome.Committed && !outcome.Reconciled))
}

func commitOutcomeIsReconciled(outcome *config.CommitOutcome) bool {
	return outcome != nil && !outcome.MaybeCommitted && outcome.Committed && outcome.Reconciled
}

// RetireDeniedConsentServers returns the names of running servers whose own
// launch gate now denies and whose sessions were detached. It never consults
// current config. Call periodically with a fresh context: a skipped session
// remains eligible on the next pass, even without a new consent event.
func (o *Owner) RetireDeniedConsentServers(ctx context.Context) []string {
	if o == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	running := maps.Collect(sessions.Seq2())
	var retired []string
	for _, name := range slices.Sorted(maps.Keys(running)) {
		if ctx.Err() != nil {
			break
		}
		checked := running[name]
		gate := checked.launchAdmission
		if gate == nil {
			continue
		}
		// INV-06: consent-record I/O runs outside lifecycleMu and server leases.
		admissionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		denied := gate.AuthorizeMCPLaunch(admissionCtx) != nil
		cancel()
		if !denied {
			continue
		}
		leaseCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		lease := serverLeaseFor(name)
		locked := lease.lockContext(leaseCtx, true)
		cancel()
		if !locked {
			continue
		}
		lifecycleMu.Lock()
		session, ok := sessions.Get(name)
		if owner != o && !o.standalone || o.closing || ctx.Err() != nil || !ok || session != checked {
			lifecycleMu.Unlock()
			lease.Unlock()
			continue
		}
		session.closeStateMu.Lock()
		foreign := session.owner != o && (session.owner != nil || o.standalone)
		session.closeStateMu.Unlock()
		if foreign { // INV-02: never detach another owner's session.
			lifecycleMu.Unlock()
			lease.Unlock()
			continue
		}
		// Detach without creating an admission or init reference. A candidate
		// registered under this name carries its own admission (a denied one
		// fails its launch check or is retired on the next pass), so its context
		// and epoch stay; with none, the epoch fences the detached session.
		if len(o.serverCancels[name]) == 0 {
			o.serverEpochs[name]++
		}
		detached := detachSessionLifecycleLocked(name)
		clearAdvertised(name)
		setState(name, StateDisabled, nil, nil, Counts{})
		lifecycleMu.Unlock()
		lease.Unlock()
		retireMCPClient(name, detached)
		publishStateEvent(name, StateDisabled, nil, Counts{})
		slog.Info("Stopped MCP server after consent revocation", "name", name)
		retired = append(retired, name)
	}
	return retired
}
