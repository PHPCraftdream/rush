package mcp

import (
	"context"
	"iter"
	"log/slog"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp/mcpdial"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type refreshKind uint8

const (
	refreshToolsKind refreshKind = iota
	refreshPromptsKind
	refreshResourcesKind
)

type refreshKey struct {
	name           string
	kind           refreshKind
	epoch          uint64
	candidateToken uint64
}

type refreshRequest struct {
	kind      refreshKind
	name      string
	cfg       *config.ConfigStore
	admission serverAdmission
	// deferUntilCommit retains a notification received before its candidate
	// session is published.
	deferUntilCommit bool
	// candidateToken keeps a deferred notification attached to the exact
	// candidate admission. It must not be inferred from the server name.
	candidateToken uint64
	// rawEvents counts notifications deferred with this refresh. They become
	// observable only after the candidate commits successfully.
	rawEvents uint
}

func (o *Owner) refreshLoop() {
	defer o.refreshWG.Done()
	defer close(o.refreshDone)
	for {
		select {
		case <-o.lifecycleCtx.Done():
			return
		case <-o.refreshCh:
			for {
				request, ok := o.nextRefresh()
				if !ok {
					break
				}
				o.runRefresh(request)
				select {
				case <-o.lifecycleCtx.Done():
					return
				default:
				}
			}
		}
	}
}

func (o *Owner) nextRefresh() (refreshRequest, bool) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	for key, request := range o.refreshPending {
		if request.deferUntilCommit {
			if !request.admission.notificationsValidLocked() {
				delete(o.refreshPending, key)
				continue
			}
			// A deferred request is activated only by the exact candidate
			// admission that owns it. Seeing a session under the same name is
			// insufficient: during same-name replacement it is the old session.
			continue
		}
		if !request.admission.validLocked() {
			delete(o.refreshPending, key)
			continue
		}
		delete(o.refreshPending, key)
		o.refreshRunning[key] = struct{}{}
		return request, true
	}
	return refreshRequest{}, false
}

func (o *Owner) enqueueRefresh(request refreshRequest) {
	lifecycleMu.Lock()
	wake := o.enqueueRefreshLocked(request)
	lifecycleMu.Unlock()
	if wake {
		o.signalRefresh()
	}
}

// enqueueRefreshLocked admits one generation of refresh work. lifecycleMu
// must be held by the caller.
func (o *Owner) enqueueRefreshLocked(request refreshRequest) bool {
	if owner != o && !o.standalone || request.admission.owner != o ||
		!request.admission.notificationsValidLocked() {
		return false
	}
	key := refreshKeyForRequest(request)
	if existing, exists := o.refreshPending[key]; exists {
		if request.deferUntilCommit && existing.deferUntilCommit &&
			existing.candidateToken == request.candidateToken {
			existing.rawEvents += request.rawEvents
			o.refreshPending[key] = existing
		}
		return false
	}
	// If the same key is already running, retaining one pending request marks
	// it dirty. The worker will run it once more after the in-flight snapshot
	// returns, coalescing any further notifications into that rerun.
	o.refreshPending[key] = request
	return true
}

func (o *Owner) signalRefresh() {
	select {
	case o.refreshCh <- struct{}{}:
	default:
		// The pending map is the authoritative queue. The channel is only a
		// wake-up edge, so a saturated channel does not drop a refresh.
	}
}

// activateRefreshesLocked atomically transitions deferred refreshes for one
// exact committed candidate and returns raw notifications that may now be
// published. lifecycleMu must be held by the caller.
func (o *Owner) activateRefreshesLocked(admission *serverAdmission) ([]Event, bool) {
	if admission == nil || admission.serverCancelToken == 0 {
		return nil, false
	}
	wake := false
	var events []Event
	for key, request := range o.refreshPending {
		if !request.deferUntilCommit || request.candidateToken != admission.serverCancelToken {
			continue
		}
		delete(o.refreshPending, key)
		request.deferUntilCommit = false
		request.candidateToken = 0
		request.admission.committed = admission.committed
		request.admission.committedName = admission.committedName
		request.admission.committedEpoch = admission.committedEpoch
		request.admission.mcpRevision = admission.mcpRevision
		request.admission.resolverRevision = admission.resolverRevision
		request.admission.mcpAdmission = admission.mcpAdmission
		request.admission.configIdentity = admission.configIdentity
		request.admission.hasConfigIdentity = admission.hasConfigIdentity
		request.admission.publishedSession = admission.publishedSession
		if request.admission.committedName == "" {
			request.admission.committedName = admission.name
			request.admission.committedEpoch = admission.epoch
		}
		request.admission.committed = true
		requestKey := refreshKeyForRequest(request)
		if _, exists := o.refreshPending[requestKey]; !exists {
			o.refreshPending[requestKey] = request
			wake = true
		}
		for range request.rawEvents {
			events = append(events, Event{
				Type: listChangedEventType(request.kind),
				Name: request.name,
			})
		}
	}
	return events, wake
}

func publishListChangedEvents(events []Event) {
	for _, event := range events {
		broker.Publish(pubsub.UpdatedEvent, event)
	}
}

func publishListChangedEventsOn(brokerForEvent *pubsub.Broker[Event], events []Event) {
	for _, event := range events {
		brokerForEvent.Publish(pubsub.UpdatedEvent, event)
	}
}

func (o *Owner) discardDeferredRefreshesLocked(candidateToken uint64) {
	for key, request := range o.refreshPending {
		if request.deferUntilCommit && request.candidateToken == candidateToken {
			delete(o.refreshPending, key)
		}
	}
}

func refreshKeyForRequest(request refreshRequest) refreshKey {
	epoch := request.admission.epoch
	if request.admission.committedName != "" {
		epoch = request.admission.committedEpoch
	}
	return refreshKey{
		name:           request.name,
		kind:           request.kind,
		epoch:          epoch,
		candidateToken: request.candidateToken,
	}
}

const refreshRequestTimeout = 15 * time.Second

func (o *Owner) runRefresh(request refreshRequest) {
	epoch := request.admission.epoch
	if request.admission.committedName != "" {
		epoch = request.admission.committedEpoch
	}
	key := refreshKeyForRequest(request)
	defer func() {
		lifecycleMu.Lock()
		delete(o.refreshRunning, key)
		lifecycleMu.Unlock()
	}()
	if !request.admission.valid() {
		return
	}
	// Refresh owns a temporary lifecycle reference while it holds the server
	// read lease and performs the SDK list call.
	refreshTimeout := refreshRequestTimeout
	if mcpConfig, ok := request.cfg.MCPConfig(request.name); ok && mcpConfig.Timeout > 0 {
		refreshTimeout = mcpdial.Timeout(mcpConfig)
	}
	refreshCtx, cancelRefresh := context.WithTimeout(o.lifecycleCtx, refreshTimeout)
	defer cancelRefresh()
	refreshAdmission, err := o.admitServer(refreshCtx, request.cfg, request.name, false)
	if err != nil || refreshAdmission.epoch != epoch {
		if err == nil {
			refreshAdmission.done()
		}
		return
	}
	defer refreshAdmission.done()
	refreshAdmission.committed = true
	refreshAdmission.committedName = request.admission.committedName
	refreshAdmission.committedEpoch = epoch
	refreshAdmission.publishedSession = request.admission.publishedSession
	refreshAdmission.configIdentity = request.admission.configIdentity
	refreshAdmission.hasConfigIdentity = request.admission.hasConfigIdentity
	refreshAdmission.epoch = epoch
	refreshAdmission.ctx = refreshCtx
	switch request.kind {
	case refreshToolsKind:
		refreshTools(refreshCtx, request.cfg, request.name, &refreshAdmission)
	case refreshPromptsKind:
		refreshPrompts(request.name, &refreshAdmission)
	case refreshResourcesKind:
		refreshResources(request.name, &refreshAdmission)
	}
}

func notifyListChanged(admission *serverAdmission, name string, kind refreshKind) {
	eventType := listChangedEventType(kind)
	if admission == nil || admission.owner == nil {
		lifecycleMu.Lock()
		broker.Publish(pubsub.UpdatedEvent, Event{Type: eventType, Name: name})
		lifecycleMu.Unlock()
		return
	}

	// Admission, queueing, and the raw notification form one lifecycle
	// transition. A delete or disable that wins the lifecycle lock first will
	// invalidate the generation and suppress both the refresh and its event.
	lifecycleMu.Lock()
	if !admission.notificationsValidLocked() {
		committed := admission.committed
		lifecycleMu.Unlock()
		if committed {
			fenceInvalidCommittedNotification(admission)
		}
		return
	}
	request := refreshRequest{
		kind:      kind,
		name:      name,
		cfg:       admission.cfg,
		admission: *admission,
	}
	if !admission.committed && admission.candidate && admission.serverCancelToken != 0 {
		// Any uncommitted admission is a candidate, including InitializeSingle
		// when it is replacing an already published same-name session. Its
		// notification must remain attached to this exact token until commit.
		request.deferUntilCommit = true
		request.candidateToken = admission.serverCancelToken
		request.rawEvents = 1
	}
	wake := admission.owner.enqueueRefreshLocked(request)
	if request.deferUntilCommit {
		lifecycleMu.Unlock()
		if wake {
			admission.owner.signalRefresh()
		}
		return
	}
	if !wake {
		// A duplicate pending/running request is still a valid notification;
		// only generation admission decides whether its raw event is published.
		if owner != admission.owner || admission.owner.closing ||
			!admission.notificationsValidLocked() {
			lifecycleMu.Unlock()
			return
		}
	}
	broker.Publish(pubsub.UpdatedEvent, Event{Type: eventType, Name: name})
	lifecycleMu.Unlock()
	if wake {
		admission.owner.signalRefresh()
	}
}

func fenceInvalidCommittedNotification(admission *serverAdmission) {
	if admission == nil || admission.owner == nil {
		return
	}
	name := admission.committedName
	if name == "" {
		name = admission.name
	}
	lease := serverLeaseFor(name)
	lease.Lock()
	lifecycleMu.Lock()
	current, exists := sessions.Get(name)
	registered := admission.owner.committedAdmissions[name] == admission ||
		(admission.owner.committedAdmissions[name] == nil && current == admission.publishedSession)
	if registered && exists && current == admission.publishedSession && !admission.committedValidLocked() {
		cancels := admission.owner.invalidateServerLocked(name)
		detached := detachSessionLifecycleLocked(name)
		clearAdvertised(name)
		setState(name, StateDisabled, nil, nil, Counts{})
		lifecycleMu.Unlock()
		lease.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		retireMCPClient(name, detached)
		publishStateEvent(name, StateDisabled, nil, Counts{})
		return
	}
	lifecycleMu.Unlock()
	lease.Unlock()
}

// detachInvalidCommittedSessionLocked removes only the exact published
// session represented by admission. The caller holds the server lease and
// lifecycleMu, in that order.
func (o *Owner) detachInvalidCommittedSessionLocked(name string, session *ClientSession, cfg *config.ConfigStore) ([]context.CancelFunc, *ClientSession, bool) {
	if o == nil || session == nil || cfg == nil {
		return nil, nil, false
	}
	admission := o.committedAdmissions[name]
	if admission == nil || admission.cfg != cfg || admission.publishedSession != session || admission.committedValidLocked() {
		return nil, nil, false
	}
	cancels := o.invalidateServerLocked(name)
	detached := detachSessionLifecycleLocked(name)
	clearAdvertised(name)
	setState(name, StateDisabled, nil, nil, Counts{})
	return cancels, detached, true
}

func listChangedEventType(kind refreshKind) EventType {
	switch kind {
	case refreshPromptsKind:
		return EventPromptsListChanged
	case refreshResourcesKind:
		return EventResourcesListChanged
	default:
		return EventToolsListChanged
	}
}

type Prompt = mcp.Prompt

var allPrompts = csync.NewMap[string, []*Prompt]()

// Prompts returns all available MCP prompts.
func Prompts() iter.Seq2[string, []*Prompt] {
	return allPrompts.Seq2()
}

// Prompts returns all available MCP prompts.
// A nil receiver resolves the process-current owner exactly like the
// package-level Prompts function, so callers holding an optional owner can
// call the method unconditionally.
func (o *Owner) Prompts() iter.Seq2[string, []*Prompt] {
	if o == nil {
		return Prompts()
	}
	// The registry data is shared name-keyed state; owner-scoping of reads
	// happens through IsConfigured filtering at consumers.
	return Prompts()
}

// GetPromptMessages retrieves the content of an MCP prompt with the given arguments.
func GetPromptMessages(ctx context.Context, cfg *config.ConfigStore, clientName, promptName string, args map[string]string) ([]string, error) {
	lease, err := getOrRenewClient(ctx, cfg, clientName)
	if err != nil {
		return nil, err
	}
	defer lease.close()
	result, err := lease.session.GetPrompt(lease.ctx, &mcp.GetPromptParams{
		Name:      promptName,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}

	var messages []string
	for _, msg := range result.Messages {
		if msg.Role != "user" {
			continue
		}
		if textContent, ok := msg.Content.(*mcp.TextContent); ok {
			messages = append(messages, textContent.Text)
		}
	}
	return messages, nil
}

// GetPromptMessages retrieves the content of an MCP prompt with the given
// arguments.
// A nil receiver resolves the process-current owner exactly like the
// package-level GetPromptMessages function, so callers holding an optional
// owner can call the method unconditionally.
func (o *Owner) GetPromptMessages(ctx context.Context, cfg *config.ConfigStore, clientName, promptName string, args map[string]string) ([]string, error) {
	if o == nil {
		return GetPromptMessages(ctx, cfg, clientName, promptName, args)
	}
	lease, err := getOrRenewClientForOwner(o, ctx, cfg, clientName)
	if err != nil {
		return nil, err
	}
	defer lease.close()
	result, err := lease.session.GetPrompt(lease.ctx, &mcp.GetPromptParams{
		Name:      promptName,
		Arguments: args,
	})
	if err != nil {
		return nil, err
	}

	var messages []string
	for _, msg := range result.Messages {
		if msg.Role != "user" {
			continue
		}
		if textContent, ok := msg.Content.(*mcp.TextContent); ok {
			messages = append(messages, textContent.Text)
		}
	}
	return messages, nil
}

// RefreshPrompts gets the updated list of prompts from the MCP and updates the
// global state.
func RefreshPrompts(ctx context.Context, name string) {
	lease, err := currentClientLease(ctx, name)
	if err != nil {
		slog.Warn("Refresh prompts: no session", "name", name)
		return
	}
	defer lease.close()

	prompts, err := getPrompts(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}

	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		updatePrompts(name, prompts)
		prev, _ := states.Get(name)
		prev.Counts.Prompts = len(prompts)
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
}

// RefreshPrompts gets the updated list of prompts from the MCP and updates the
// global state.
// A nil receiver resolves the process-current owner exactly like the
// package-level RefreshPrompts function, so callers holding an optional owner
// can call the method unconditionally.
func (o *Owner) RefreshPrompts(ctx context.Context, name string) {
	if o == nil {
		RefreshPrompts(ctx, name)
		return
	}
	lease, err := currentClientLeaseForOwner(o, ctx, name)
	if err != nil {
		slog.Warn("Refresh prompts: no session", "name", name)
		return
	}
	defer lease.close()

	prompts, err := getPrompts(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}

	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		updatePrompts(name, prompts)
		prev, _ := states.Get(name)
		prev.Counts.Prompts = len(prompts)
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		publishStateEvent(name, StateConnected, nil, counts)
	})
}

func refreshPrompts(name string, admission *serverAdmission) {
	lease, err := currentClientLeaseFor(admission.ctx, name, admission)
	if err != nil {
		return
	}
	defer lease.close()
	prompts, err := getPrompts(lease.ctx, lease.session)
	if err != nil {
		var counts Counts
		lease.publishIfCurrent(lease.ctx, func() {
			previous, _ := states.Get(name)
			counts = previous.Counts
			setState(name, StateError, err, lease.session, counts)
		}, func() {
			publishStateEvent(name, StateError, err, counts)
		})
		return
	}
	var counts Counts
	lease.publishIfCurrent(lease.ctx, func() {
		updatePrompts(name, prompts)
		prev, _ := states.Get(name)
		prev.Counts.Prompts = len(prompts)
		counts = prev.Counts
		setState(name, StateConnected, nil, lease.session, counts)
	}, func() {
		broker.Publish(pubsub.UpdatedEvent, Event{
			Type: EventStateChanged, Name: name, State: StateConnected, Counts: counts,
		})
	})
}

func getPrompts(ctx context.Context, c *ClientSession) ([]*Prompt, error) {
	if c.InitializeResult().Capabilities.Prompts == nil {
		return nil, nil
	}
	var prompts []*Prompt
	for prompt, err := range c.Prompts(ctx, &mcp.ListPromptsParams{}) {
		if err != nil {
			return nil, err
		}
		prompts = append(prompts, prompt)
	}
	return prompts, nil
}

// updatePrompts updates the global mcpPrompts and mcpClient2Prompts maps
func updatePrompts(mcpName string, prompts []*Prompt) {
	if len(prompts) == 0 {
		allPrompts.Del(mcpName)
		return
	}
	allPrompts.Set(mcpName, prompts)
}

// mcpReloadAfterSuccessHook is a deterministic test seam for the boundary
// between a successful disk reload and uncertainty finalization.
var mcpReloadAfterSuccessHook func()

var mcpInitTestHooks struct {
	sync.Mutex
	afterWaitGroupDone            func()
	beforeSkippedAdmission        func(string, config.MCPAdmissionSnapshot)
	beforeAdmissionTurn           func(string)
	beforeAdmissionFinalValidate  func(string)
	afterAdmissionFinalRevalidate func(string)
	beforeCloseRequest            func(*Owner)
}

func runBeforeAdmissionTurn(name string) {
	mcpInitTestHooks.Lock()
	hook := mcpInitTestHooks.beforeAdmissionTurn
	mcpInitTestHooks.Unlock()
	if hook != nil {
		hook(name)
	}
}

func runBeforeAdmissionFinalValidate(name string) {
	mcpInitTestHooks.Lock()
	hook := mcpInitTestHooks.beforeAdmissionFinalValidate
	mcpInitTestHooks.Unlock()
	if hook != nil {
		hook(name)
	}
}

func runAfterAdmissionFinalRevalidate(name string) {
	mcpInitTestHooks.Lock()
	hook := mcpInitTestHooks.afterAdmissionFinalRevalidate
	mcpInitTestHooks.Unlock()
	if hook != nil {
		hook(name)
	}
}

func runBeforeCloseRequest(owner *Owner) {
	mcpInitTestHooks.Lock()
	hook := mcpInitTestHooks.beforeCloseRequest
	mcpInitTestHooks.Unlock()
	if hook != nil {
		hook(owner)
	}
}

func setState(name string, state State, err error, client *ClientSession, counts Counts) {
	info := ClientInfo{
		Name:   name,
		State:  state,
		Error:  err,
		Client: client,
		Counts: counts,
	}
	if state == StateConnected {
		info.ConnectedAt = time.Now()
	}
	states.Set(name, info)
	stateOwners.Del(name)
}

func setAdmissionState(admission *serverAdmission, state State, err error, client *ClientSession, counts Counts) {
	if admission == nil {
		return
	}
	setState(admission.name, state, err, client, counts)
	stateOwners.Set(admission.name, admission)
}

// updateState updates the state of an MCP client and publishes an event.
func updateState(name string, state State, err error, client *ClientSession, counts Counts) {
	setState(name, state, err, client, counts)
	publishStateEvent(name, state, err, counts)
}

func updateAdmissionState(admission *serverAdmission, state State, err error, client *ClientSession, counts Counts) {
	if admission == nil {
		updateState("", state, err, client, counts)
		return
	}
	if admission.mutationResult != nil {
		mutation := admission.mutationResult
		var event Event
		var publish bool
		publicationErr := admission.cfg.WithCurrentMCPMutation(*mutation, func() error {
			event, publish = admissionStateEventUnpinned(admission, state, err, client, counts)
			return nil
		})
		if publicationErr == nil && publish {
			publishEvent(pubsub.UpdatedEvent, event)
		}
		return
	}
	updateAdmissionStateUnpinned(admission, state, err, client, counts)
}

func updateAdmissionStateUnpinned(admission *serverAdmission, state State, err error, client *ClientSession, counts Counts) {
	event, publish := admissionStateEventUnpinned(admission, state, err, client, counts)
	if publish {
		publishEvent(pubsub.UpdatedEvent, event)
	}
}

func admissionStateEventUnpinned(admission *serverAdmission, state State, err error, client *ClientSession, counts Counts) (Event, bool) {
	lifecycleMu.Lock()
	if (admission.suppressState && !admission.committed) || !admission.validLocked() {
		lifecycleMu.Unlock()
		return Event{}, false
	}
	setAdmissionState(admission, state, err, client, counts)
	event := Event{
		Type:   EventStateChanged,
		Name:   admission.name,
		State:  state,
		Error:  err,
		Counts: counts,
	}
	lifecycleMu.Unlock()
	return event, true
}

// cleanupFailedAdmission resolves a candidate-owned Starting state after a
// stale, canceled, or failed preparation without touching a newer winner.
func cleanupFailedAdmission(admission *serverAdmission, cause error) {
	if admission == nil || admission.owner == nil || admission.cfg == nil {
		return
	}
	lease := serverLeaseFor(admission.name)
	if !lease.lockContext(context.Background(), true) {
		return
	}
	var state State
	var publish bool
	lifecycleMu.Lock()
	info, exists := states.Get(admission.name)
	stateOwner, hasOwner := stateOwners.Get(admission.name)
	owned := hasOwner && stateOwner == admission && admission.stateToken != 0 &&
		admission.stateToken == admission.serverCancelToken
	if owned && exists && info.State == StateStarting && admission.owner.isCurrentLocked() &&
		admission.owner.serverEpochs[admission.name] == admission.epoch {
		current, configured := admission.cfg.MCPConfig(admission.name)
		if !configured || current.Disabled {
			state = StateDisabled
		} else {
			state = StateError
		}
		stateErr := cause
		if state == StateDisabled {
			stateErr = nil
		}
		setAdmissionState(admission, state, stateErr, nil, Counts{})
		publish = true
		cause = stateErr
	}
	lifecycleMu.Unlock()
	lease.Unlock()
	if publish {
		publishStateEvent(admission.name, state, cause, Counts{})
	}
}

func publishStateEvent(name string, state State, err error, counts Counts) {
	publishEvent(pubsub.UpdatedEvent, Event{
		Type:   EventStateChanged,
		Name:   name,
		State:  state,
		Error:  err,
		Counts: counts,
	})
}

// detachSessionLocked removes the published session while the caller holds
// the server write lease. It takes lifecycleMu before touching owner state.
func detachSessionLocked(name string) *ClientSession {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return detachSessionLifecycleLocked(name)
}

// detachSessionLifecycleLocked is the lifecycle-locked detach primitive. The
// caller holds the server lease and lifecycleMu, in that order.
func detachSessionLifecycleLocked(name string) *ClientSession {
	session, ok := sessions.Get(name)
	admissionOwner := owner
	if ok && session.owner != nil {
		admissionOwner = session.owner
	}
	if admissionOwner != nil {
		delete(admissionOwner.committedAdmissions, name)
	}
	stateOwners.Del(name)
	if ok {
		sessions.Del(name)
		return session
	}
	return nil
}
