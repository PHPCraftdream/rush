// Package mcp provides functionality for managing Model Context Protocol (MCP)
// clients within the Rush application.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp/internal/contextlock"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp/mcpdial"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
)

var (
	sessions    = csync.NewMap[string, *ClientSession]()
	states      = csync.NewMap[string, ClientInfo]()
	stateOwners = csync.NewMap[string, *serverAdmission]()
	broker      = pubsub.NewBroker[Event]()
	leases      = newLeaseRegistry()

	lifecycleMu      contextlock.RWMutex
	owner            *Owner
	initDone         = closedChannel()
	generation       uint64
	standaloneOwners = make(map[*Owner]struct{})
)

func (o *Owner) beginInit() bool {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if !o.isCurrentLocked() {
		return false
	}
	o.initCount++
	o.initWG.Add(1)
	return true
}

// beginInitialize starts one full initialization barrier for this owner. The
// barrier is opened lazily so an owner used only for single-server operations
// does not make WaitForInit wait forever.
func (o *Owner) beginInitialize() bool {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	if !o.isCurrentLocked() {
		return false
	}
	if o.fullInitCount == 0 {
		o.initStarted = true
		o.initDone = make(chan struct{})
		// A standalone owner must never clobber the installed owner's
		// initDone mirror.
		if !o.standalone {
			initDone = o.initDone
		}
	}
	o.fullInitCount++
	o.initCount++
	o.initWG.Add(1)
	return true
}

func (o *Owner) endInit() {
	lifecycleMu.Lock()
	o.initCount--
	lifecycleMu.Unlock()
	o.initWG.Done()
	mcpInitTestHooks.Lock()
	hook := mcpInitTestHooks.afterWaitGroupDone
	mcpInitTestHooks.Unlock()
	if hook != nil {
		hook()
	}
}

func (o *Owner) finishInitialize() {
	lifecycleMu.Lock()
	if o.fullInitCount > 0 {
		o.fullInitCount--
	}
	if o.fullInitCount == 0 && o.initStarted {
		o.closeInitBarrierLocked()
	}
	lifecycleMu.Unlock()
}

func (o *Owner) closeInitBarrierLocked() {
	if o.initStarted {
		select {
		case <-o.initDone:
		default:
			close(o.initDone)
		}
	}
}

// RestrictMCPToCLI option for non-interactive invocations (rush run and
// every other CLI subcommand except the bare `rush` that starts the web
// UI). The interactive web/TUI path always passes false here, so it
// keeps starting every non-disabled server exactly as before this field
// existed.
func Initialize(ctx context.Context, permissions permission.Service, cfg *config.ConfigStore, restrictToCLIEnabled bool) {
	o := currentOwner()
	if o == nil {
		var err error
		o, err = acquireImplicit()
		if err != nil {
			slog.Error("Failed to acquire MCP application owner", "error", err)
			return
		}
	}
	o.Initialize(ctx, permissions, cfg, restrictToCLIEnabled)
}

// Initialize initializes MCP clients using this owner's lifecycle barrier.
func (o *Owner) Initialize(ctx context.Context, permissions permission.Service, cfg *config.ConfigStore, restrictToCLIEnabled bool) {
	if o == nil {
		Initialize(ctx, permissions, cfg, restrictToCLIEnabled)
		return
	}
	slog.Info("Initializing MCP clients")
	// The permission service is consumed later while tools are called. Keep it
	// in the signature for compatibility with the existing startup contract.
	_ = permissions
	var wg sync.WaitGroup
	initCtx, cancel := context.WithCancel(ctx)
	lifecycleMu.Lock()
	if owner != o && !o.standalone || o.closing {
		lifecycleMu.Unlock()
		cancel()
		return
	}
	if o.config != nil && o.config != cfg {
		lifecycleMu.Unlock()
		cancel()
		slog.Warn("Rejected MCP initialization for a different config store")
		return
	}
	o.config = cfg
	lifecycleMu.Unlock()
	if err := o.reconcileAllUncertainty(ctx, cfg); err != nil {
		slog.Warn("Failed to reconcile uncertain MCP config", "err", err)
	}
	if !o.beginInitialize() {
		cancel()
		return
	}
	defer func() {
		o.finishInitialize()
		o.endInit()
	}()
	stopOwner := context.AfterFunc(o.lifecycleCtx, cancel)
	defer stopOwner()
	defer cancel()
	// Capture the server names from one immutable snapshot. Each admission then
	// captures its own config and resolver under its server lease.
	configured, _, _, _ := cfg.SnapshotWithResolverAndMCPRevisions()
	if configured == nil {
		return
	}
	for name := range configured.MCP {
		if !o.acceptsSession() {
			break
		}
		for attempt := 0; attempt < maxAdmissionRetries; attempt++ {
			lease := serverLeaseFor(name)
			if !lease.lockContext(initCtx, true) {
				break
			}
			admissionSnapshot := cfg.SnapshotMCPAdmission(name)
			if !admissionSnapshot.Exists {
				lease.Unlock()
				_ = failClosedMCP(initCtx, name)
				break
			}
			if o.isUncertain(cfg, name) {
				lease.Unlock()
				_ = failClosedMCP(initCtx, name)
				break
			}
			if admissionSnapshot.MCPConfig.Disabled || restrictToCLIEnabled && !admissionSnapshot.MCPConfig.EnabledInCLI {
				skipped, skippedErr := transitionSkippedMCP(initCtx, o, cfg, name, admissionSnapshot)
				lease.Unlock()
				skipped.finish()
				if errors.Is(skippedErr, config.ErrMCPMutationStale) {
					if admissionRetriesExhausted(attempt) {
						failClosedInitializeMCP(initCtx, name, skippedErr)
						break
					}
					if refreshErr := refreshAdmissionStore(initCtx, cfg); refreshErr != nil {
						failClosedInitializeMCP(initCtx, name, refreshErr)
						break
					}
					continue
				}
				if skippedErr != nil {
					break
				}
				if admissionSnapshot.MCPConfig.Disabled {
					slog.Debug("Skipping disabled MCP", "name", name)
				} else {
					slog.Debug("Skipping MCP not enabled for CLI mode (set enabled_in_cli or pass --all-mcp)", "name", name)
				}
				break
			}
			admission, err := o.admitServerForConfig(initCtx, cfg, name, admissionSnapshot.MCPConfig, true)
			if err != nil {
				lease.Unlock()
				break
			}
			admission.mcpRevision = admissionSnapshot.MCPRevision
			admission.resolverRevision = admissionSnapshot.ResolverRevision
			admission.mcpAdmission = admissionSnapshot
			admission.configIdentity = admissionSnapshot.MCPConfig
			admission.hasConfigIdentity = true
			resolver := admissionSnapshot.Resolver
			lease.Unlock()
			admission.candidate = true
			wg.Add(1)
			go func(name string, m config.MCPConfig, resolver config.VariableResolver, admission serverAdmission) {
				defer func() {
					wg.Done()
					admission.done()
					if r := recover(); r != nil {
						var err error
						switch v := r.(type) {
						case error:
							err = v
						case string:
							err = fmt.Errorf("panic: %s", v)
						default:
							err = fmt.Errorf("panic: %v", v)
						}
						cleanupFailedAdmission(&admission, err)
						slog.Error("Panic in MCP client initialization", "error", err, "name", name)
					}
				}()

				if err := initClientAdmittedWithRetry(initCtx, cfg, name, m, resolver, &admission); err != nil {
					slog.Debug("Failed to initialize MCP client", "name", name, "error", err)
				}
			}(name, admissionSnapshot.MCPConfig, resolver, admission)
			break
		}
	}
	wg.Wait()
}

// WaitForInit blocks until MCP initialization is complete.
// If Initialize was never called, this returns immediately.
func WaitForInit(ctx context.Context) error {
	lifecycleMu.Lock()
	done := initDone
	lifecycleMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitForInit blocks until MCP initialization is complete.
// If Initialize was never called, this returns immediately.
// A nil receiver resolves the process-current owner exactly like the
// package-level WaitForInit function, so callers holding an optional owner
// can call the method unconditionally.
func (o *Owner) WaitForInit(ctx context.Context) error {
	if o == nil {
		return WaitForInit(ctx)
	}
	lifecycleMu.Lock()
	done := o.initDone
	lifecycleMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InitializeSingle initializes a single MCP client by name.
func InitializeSingle(ctx context.Context, name string, cfg *config.ConfigStore) error {
	o := currentOwner()
	if o == nil {
		var err error
		o, err = acquireImplicit()
		if err != nil {
			return err
		}
	}
	return initializeSingleForOwner(o, ctx, name, cfg)
}

// InitializeSingle initializes a single MCP client by name.
// A nil receiver resolves the process-current owner exactly like the
// package-level InitializeSingle function, so callers holding an optional
// owner can call the method unconditionally.
func (o *Owner) InitializeSingle(ctx context.Context, name string, cfg *config.ConfigStore) error {
	if o == nil {
		return InitializeSingle(ctx, name, cfg)
	}
	return initializeSingleForOwner(o, ctx, name, cfg)
}

func initializeSingleForOwner(o *Owner, ctx context.Context, name string, cfg *config.ConfigStore) error {
	if err := o.rememberConfig(cfg); err != nil {
		return err
	}
	if err := o.reconcileUncertainty(ctx, cfg, name); err != nil {
		return err
	}
	if !o.beginInit() {
		return ErrOwnerBusy
	}
	defer o.endInit()

	for attempt := 0; attempt < maxAdmissionRetries; attempt++ {
		lease := serverLeaseFor(name)
		if !lease.lockContext(ctx, true) {
			return ctx.Err()
		}

		admissionSnapshot := cfg.SnapshotMCPAdmission(name)
		resolver := admissionSnapshot.Resolver
		m, exists := admissionSnapshot.MCPConfig, admissionSnapshot.Exists
		if !exists {
			lease.Unlock()
			return fmt.Errorf("mcp '%s' not found in configuration", name)
		}
		lifecycleMu.Lock()
		uncertain := false
		if o.isCurrentLocked() {
			_, uncertain = cfg.MCPUncertaintyVersion(name)
		}
		lifecycleMu.Unlock()
		if uncertain {
			lease.Unlock()
			return ErrMCPConfigUncertain
		}

		if m.Disabled {
			skipped, transitionErr := transitionSkippedMCP(ctx, o, cfg, name, admissionSnapshot)
			lease.Unlock()
			skipped.finish()
			if errors.Is(transitionErr, config.ErrMCPMutationStale) {
				if admissionRetriesExhausted(attempt) {
					failClosedInitializeMCP(ctx, name, transitionErr)
					return transitionErr
				}
				if refreshErr := refreshAdmissionStore(ctx, cfg); refreshErr != nil {
					failClosedInitializeMCP(ctx, name, refreshErr)
					return refreshErr
				}
				continue
			}
			if transitionErr != nil {
				return transitionErr
			}
			slog.Debug("Skipping disabled MCP", "name", name)
			return nil
		}

		admitted, err := o.admitServerForConfig(ctx, cfg, name, m, true)
		if err != nil {
			lease.Unlock()
			return err
		}
		admitted.mcpRevision = admissionSnapshot.MCPRevision
		admitted.resolverRevision = admissionSnapshot.ResolverRevision
		admitted.mcpAdmission = admissionSnapshot
		lease.Unlock()
		err = initClientAdmitted(admitted.ctx, cfg, name, m, resolver, &admitted)
		if !errors.Is(err, config.ErrMCPMutationStale) || ctx.Err() != nil || admissionRetriesExhausted(attempt) {
			if errors.Is(err, config.ErrMCPMutationStale) {
				cleanupFailedAdmission(&admitted, err)
			}
			return err
		}
		if refreshErr := refreshAdmissionStore(ctx, cfg); refreshErr != nil {
			cleanupFailedAdmission(&admitted, refreshErr)
			return refreshErr
		}
	}
	return config.ErrMCPMutationStale
}

func initClientAdmitted(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, resolver config.VariableResolver, admission *serverAdmission) error {
	return initClientAdmittedWithState(ctx, cfg, name, m, resolver, admission, true)
}

func initClientAdmittedWithState(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, resolver config.VariableResolver, admission *serverAdmission, announceStarting bool) error {
	if admission != nil {
		defer admission.done()
		lifecycleMu.Lock()
		valid := admission.validLocked()
		stale := !valid && admission.candidate && admission.configSnapshotStaleLocked()
		lifecycleMu.Unlock()
		if !valid {
			err := ErrOwnerBusy
			if stale {
				err = config.ErrMCPMutationStale
			} else {
				cleanupFailedAdmission(admission, err)
			}
			return err
		}
	}
	if announceStarting {
		if admission == nil {
			updateState(name, StateStarting, nil, nil, Counts{})
		} else {
			updateAdmissionState(admission, StateStarting, nil, nil, Counts{})
		}
	}

	operationCtx := ctx
	if admission != nil {
		var finish func()
		operationCtx, finish = admission.owner.operationContext(ctx)
		defer finish()
	}
	prepared, err := prepareClient(operationCtx, cfg, name, m, resolver, admission)
	if err != nil {
		if !errors.Is(err, config.ErrMCPMutationStale) {
			cleanupFailedAdmission(admission, err)
		}
		return err
	}
	err = publishPreparedClient(cfg, name, prepared, admission)
	if err != nil {
		if !errors.Is(err, config.ErrMCPMutationStale) {
			cleanupFailedAdmission(admission, err)
		}
	}
	return err
}

type preparedClient struct {
	session *ClientSession
	tools   []*Tool
	prompts []*Prompt
}

// prepareClient establishes and interrogates a client without publishing any
// session, tools, prompts, resources, or state. The caller decides when the
// prepared client becomes visible.
func prepareClient(ctx context.Context, cfg *config.ConfigStore, name string, m config.MCPConfig, resolver config.VariableResolver, admission *serverAdmission) (*preparedClient, error) {
	// createSession handles its own timeout internally.
	session, err := createSessionWithAdmission(ctx, name, m, resolver, admission)
	if err != nil {
		return nil, err
	}

	// Discovery runs after the connect timer is disarmed; bound the rest of
	// the unpublished preparation with the same initialization timeout. The
	// published session keeps its own lifetime context.
	discoveryCtx, cancelDiscovery := context.WithTimeout(ctx, mcpdial.Timeout(m))
	defer cancelDiscovery()
	tools, err := getTools(discoveryCtx, session)
	if err != nil {
		slog.Error("Error listing tools", "error", err, "name", name)
		if admission == nil || (!admission.suppressState && admission.valid()) {
			if admission == nil {
				updateState(name, StateError, err, nil, Counts{})
			} else {
				updateAdmissionState(admission, StateError, err, nil, Counts{})
			}
		}
		_ = session.Close()
		return nil, err
	}

	prompts, err := getPrompts(discoveryCtx, session)
	if err != nil {
		slog.Error("Error listing prompts", "error", err, "name", name)
		if admission == nil || (!admission.suppressState && admission.valid()) {
			if admission == nil {
				updateState(name, StateError, err, nil, Counts{})
			} else {
				updateAdmissionState(admission, StateError, err, nil, Counts{})
			}
		}
		_ = session.Close()
		return nil, err
	}

	if admission != nil {
		lifecycleMu.Lock()
		valid := admission.validLocked()
		stale := !valid && admission.candidate && admission.configSnapshotStaleLocked()
		lifecycleMu.Unlock()
		if !valid {
			_ = session.Close()
			if stale {
				return nil, config.ErrMCPMutationStale
			}
			return nil, ErrOwnerBusy
		}
	}
	return &preparedClient{session: session, tools: tools, prompts: prompts}, nil
}

func publishPreparedClient(cfg *config.ConfigStore, name string, prepared *preparedClient, admission *serverAdmission) error {
	if admission != nil && admission.mutationResult != nil {
		return publishPreparedClientWithMutation(cfg, name, prepared, admission)
	}
	session := prepared.session
	lease := serverLeaseFor(name)
	lockCtx := context.Background()
	if admission != nil && admission.ctx != nil {
		lockCtx = admission.ctx
	}
	if !lease.lockContext(lockCtx, true) {
		closeMCPClient(name, session)
		return lockCtx.Err()
	}
	var oldSession *ClientSession
	var err error
	publication := func() error {
		oldSession, err = publishPreparedClientLocked(cfg, name, prepared, admission)
		return err
	}
	if admission != nil {
		snapshot := admission.mcpAdmission
		if snapshot.Config == nil {
			snapshot = cfg.SnapshotMCPAdmission(name)
		}
		err = cfg.WithCurrentMCPAdmissionContext(lockCtx, snapshot, name, func(guard config.MCPAdmissionGuard) error {
			return withMCPAdmissionFinalTurn(lockCtx, name, guard, func() error {
				oldSession, err = publishPreparedClientUnderLifecycle(cfg, name, prepared, admission)
				return err
			})
		})
	} else {
		err = publication()
	}
	lease.Unlock()
	if err != nil {
		closeMCPClient(name, session)
		return err
	}
	if oldSession != nil && oldSession != session {
		retireMCPClient(name, oldSession)
	}
	return nil
}

func publishPreparedClientWithMutation(cfg *config.ConfigStore, name string, prepared *preparedClient, admission *serverAdmission) error {
	if admission == nil || admission.mutationResult == nil {
		return publishPreparedClient(cfg, name, prepared, admission)
	}
	session := prepared.session
	lockCtx := context.Background()
	if admission.ctx != nil {
		lockCtx = admission.ctx
	}
	lease := serverLeaseFor(name)
	if !lease.lockContext(lockCtx, true) {
		closeMCPClient(name, session)
		return lockCtx.Err()
	}
	var oldSession *ClientSession
	publicationErr := cfg.WithCurrentMCPMutation(*admission.mutationResult, func() error {
		var err error
		oldSession, err = publishPreparedClientLocked(cfg, name, prepared, admission)
		return err
	})
	lease.Unlock()
	if publicationErr != nil {
		closeMCPClient(name, session)
		return publicationErr
	}
	if oldSession != nil && oldSession != session {
		retireMCPClient(name, oldSession)
	}
	return nil
}

func publishPreparedClientLockedWithMutation(
	cfg *config.ConfigStore,
	name string,
	prepared *preparedClient,
	admission *serverAdmission,
) (*ClientSession, error) {
	if admission == nil || admission.mutationResult == nil {
		return publishPreparedClientLocked(cfg, name, prepared, admission)
	}
	var oldSession *ClientSession
	err := cfg.WithCurrentMCPMutation(*admission.mutationResult, func() error {
		var err error
		oldSession, err = publishPreparedClientLocked(cfg, name, prepared, admission)
		return err
	})
	return oldSession, err
}

// publishPreparedClientLocked publishes a prepared client while the caller
// holds the server write lease. Keeping durable commit and publication in one
// lease transition closes the post-commit race with RemoveServer. The caller
// must close a rejected candidate and retire the replaced session after it
// releases the lease; those operations may touch the network.
func publishPreparedClientLocked(cfg *config.ConfigStore, name string, prepared *preparedClient, admission *serverAdmission) (*ClientSession, error) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return publishPreparedClientUnderLifecycle(cfg, name, prepared, admission)
}

func publishPreparedClientUnderLifecycle(cfg *config.ConfigStore, name string, prepared *preparedClient, admission *serverAdmission) (*ClientSession, error) {
	session := prepared.session
	tools := prepared.tools
	prompts := prepared.prompts
	if admission != nil && !admission.validLocked() {
		stale := admission.candidate && admission.configSnapshotStaleLocked()
		if stale {
			return nil, config.ErrMCPMutationStale
		}
		return nil, ErrOwnerBusy
	}
	if _, ok := cfg.MCPConfig(name); !ok {
		return nil, ErrOwnerBusy
	}
	if currentConfig, _ := cfg.MCPConfig(name); currentConfig.Disabled {
		return nil, ErrOwnerBusy
	}
	if admission != nil && admission.suppressUntilCommit && !admission.committed && !admission.publishingPrepared {
		if admission.prepared != nil {
			return nil, ErrOwnerBusy
		}
		admission.prepared = prepared
		return nil, nil
	}
	if !session.promoteContext() {
		return nil, ErrOwnerBusy
	}
	oldSession, _ := sessions.Get(name)
	toolCount := updateTools(cfg, name, tools)
	updatePrompts(name, prompts)
	sessionOwner := owner
	if admission != nil && admission.owner != nil {
		sessionOwner = admission.owner
	}
	if sessionOwner != nil {
		sessionOwner.trackSessionLocked(session, name)
	}
	sessions.Set(name, session)
	if admission != nil {
		admission.committed = true
		admission.committedName = name
		admission.committedEpoch = admission.owner.serverEpochs[name]
		admission.publishedSession = session
		if current, ok := cfg.MCPConfig(name); ok {
			admission.configIdentity = current
			admission.hasConfigIdentity = true
		}
		if snapshot := cfg.SnapshotMCPAdmission(name); snapshot.Exists {
			admission.mcpRevision = snapshot.MCPRevision
			admission.resolverRevision = snapshot.ResolverRevision
			admission.mcpAdmission = snapshot
		}
		admission.owner.committedAdmissions[name] = admission
	}
	counts := Counts{
		Tools:   toolCount,
		Prompts: len(prompts),
	}
	setState(name, StateConnected, nil, session, counts)
	var pendingEvents []Event
	wakeRefresh := false
	if admission != nil && admission.owner != nil {
		pendingEvents, wakeRefresh = admission.owner.activateRefreshesLocked(admission)
	}
	brokerForEvent := broker
	if wakeRefresh {
		admission.owner.signalRefresh()
	}
	brokerForEvent.Publish(pubsub.UpdatedEvent, Event{
		Type: EventStateChanged, Name: name, State: StateConnected, Counts: counts,
	})
	publishListChangedEventsOn(brokerForEvent, pendingEvents)

	return oldSession, nil
}

type preparedClientFunc func(context.Context, *config.ConfigStore, string, config.MCPConfig, config.VariableResolver, *serverAdmission) (*preparedClient, error)

// withMCPAdmissionFinalTurn revalidates the pinned source token before taking
// lifecycleMu, then verifies its bytes at the final publication boundary.
func withMCPAdmissionFinalTurn(ctx context.Context, name string, guard config.MCPAdmissionGuard, mutate func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	runBeforeAdmissionTurn(name)
	runBeforeAdmissionFinalValidate(name)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := guard.RevalidateCurrentContext(ctx); err != nil {
		return err
	}
	runAfterAdmissionFinalRevalidate(name)
	if !lifecycleMu.LockContext(ctx, true) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	defer lifecycleMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := guard.FinalValidateCurrentContext(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return mutate()
}

const maxAdmissionRetries = 2

func admissionRetriesExhausted(attempt int) bool {
	return attempt+1 >= maxAdmissionRetries
}

func initClientAdmittedWithRetry(
	ctx context.Context,
	cfg *config.ConfigStore,
	name string,
	m config.MCPConfig,
	resolver config.VariableResolver,
	admission *serverAdmission,
) error {
	for attempt := 0; attempt < maxAdmissionRetries; attempt++ {
		err := initClientAdmitted(admission.ctx, cfg, name, m, resolver, admission)
		if !errors.Is(err, config.ErrMCPMutationStale) {
			return err
		}
		if ctx.Err() != nil || admissionRetriesExhausted(attempt) {
			cleanupFailedAdmission(admission, err)
			return err
		}
		if refreshErr := refreshAdmissionStore(ctx, cfg); refreshErr != nil {
			cleanupFailedAdmission(admission, refreshErr)
			return refreshErr
		}

		next, nextConfig, nextResolver, retryErr := retryAdmission(ctx, cfg, name, admission.owner)
		if retryErr != nil {
			cleanupFailedAdmission(admission, retryErr)
			return retryErr
		}
		if next == nil {
			return nil
		}
		admission = next
		m = nextConfig
		resolver = nextResolver
	}
	return config.ErrMCPMutationStale
}

func refreshAdmissionStore(ctx context.Context, cfg *config.ConfigStore) error {
	if cfg == nil || cfg.WorkingDir() == "" {
		return nil
	}
	return cfg.ReloadFromDisk(ctx)
}

func retryAdmission(
	ctx context.Context,
	cfg *config.ConfigStore,
	name string,
	o *Owner,
) (*serverAdmission, config.MCPConfig, config.VariableResolver, error) {
	lease := serverLeaseFor(name)
	if !lease.lockContext(ctx, true) {
		return nil, config.MCPConfig{}, nil, ctx.Err()
	}
	snapshot := cfg.SnapshotMCPAdmission(name)
	if !snapshot.Exists {
		lease.Unlock()
		return nil, config.MCPConfig{}, nil, fmt.Errorf("mcp '%s' not found in configuration", name)
	}
	if snapshot.MCPConfig.Disabled {
		skipped, err := transitionSkippedMCP(ctx, o, cfg, name, snapshot)
		lease.Unlock()
		skipped.finish()
		return nil, config.MCPConfig{}, nil, err
	}
	next, err := o.admitServerForConfig(ctx, cfg, name, snapshot.MCPConfig, true)
	if err == nil {
		next.mcpAdmission = snapshot
		next.mcpRevision = snapshot.MCPRevision
		next.resolverRevision = snapshot.ResolverRevision
	}
	lease.Unlock()
	if err != nil {
		return nil, config.MCPConfig{}, nil, err
	}
	return &next, snapshot.MCPConfig, snapshot.Resolver, nil
}

func ownerGeneration(o *Owner) uint64 {
	if o == nil {
		return 0
	}
	return o.generation
}

func admissionEpoch(admission *serverAdmission, o *Owner, name string) uint64 {
	if admission != nil {
		if admission.committedName != "" {
			return admission.committedEpoch
		}
		return admission.epoch
	}
	if o == nil {
		return 0
	}
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return o.serverEpochs[name]
}

func discardPreparedClient(admission *serverAdmission) *ClientSession {
	if admission == nil || admission.prepared == nil {
		return nil
	}
	prepared := admission.prepared
	admission.prepared = nil
	return prepared.session
}
