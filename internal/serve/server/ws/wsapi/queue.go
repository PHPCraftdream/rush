// The queue wire (branch 4 of docs/plans/2026-12-26-web-server-queue-plan.md):
// v1 protocol commands over the live gate. Everything is gated per app by
// App.QueueWired (branch 5's wiring gate: reconcile-before-enabling) -- there
// is no global or env override -- and mutating commands additionally by the
// per-connection handshake of plan 2.0.
package wsapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"

	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/queuewire"
	hub "github.com/PHPCraftdream/rush/internal/serve/server/hub"
	wire "github.com/PHPCraftdream/rush/internal/serve/server/wire"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	"github.com/PHPCraftdream/rush/internal/store/db"
)

const queueProtocolV1 = 1

// queueCapabilities is the plan-2.0 capability set.
type queueCapabilities struct {
	CapNormal bool `json:"capNormal"`
	CapActive bool `json:"capActive"`
}

func queueCapabilitiesV1() queueCapabilities {
	// capActive ships with branch 6 (plan 5.3: targeted interrupt; inject
	// is branch 7 and still refused below).
	return queueCapabilities{CapNormal: true, CapActive: true}
}

// queueWireAttachment is one attachment on the wire. Data rides JSON as a
// base64 string ([]byte marshals natively).
type queueWireAttachment struct {
	SHA256   string `json:"sha256,omitempty"`
	FileName string `json:"fileName"`
	MimeType string `json:"mimeType"`
	Data     []byte `json:"base64,omitempty"`
}

// queueItemWire is one queue item on the wire: descriptors only, never bytes
// (plan 2.1).
type queueItemWire struct {
	ID          string                           `json:"id"`
	ClientOpID  string                           `json:"clientOpId"`
	Seq         int64                            `json:"seq"`
	Revision    int64                            `json:"revision"`
	State       string                           `json:"state"`
	Content     string                           `json:"content"`
	Attachments []queueplan.AttachmentDescriptor `json:"attachments,omitempty"`
	ExecutionID string                           `json:"executionId,omitempty"`
	LastError   string                           `json:"lastError,omitempty"`
}

// queueStatePayload is the queue_state reply (plan 2.1).
type queueStatePayload struct {
	SessionID     string            `json:"sessionID"`
	QueueProtocol int               `json:"queueProtocol"`
	Capabilities  queueCapabilities `json:"capabilities"`
	SnapshotEpoch int64             `json:"snapshotEpoch"`
	QueueRevision int64             `json:"queueRevision"`
	Items         []queueItemWire   `json:"items"`
	Summary       map[string]int64  `json:"summary"`
	HasMore       bool              `json:"hasMore"`
	PageToken     string            `json:"pageToken,omitempty"`
	DoneItems     []queueItemWire   `json:"doneItems"`
	DoneHasMore   bool              `json:"doneHasMore"`
	DonePageToken string            `json:"donePageToken,omitempty"`
	// ActiveTarget is the plan-2.3a opaque wire token of the session's
	// live generation, served ONLY inside this authorized reply (never
	// broadcast, never in queue_hint, never logged). Empty when the
	// session is idle — honest absence, no guessing.
	ActiveTarget string `json:"activeTarget,omitempty"`
}

// queueSnapshotRequest is the queue_snapshot request.
type queueSnapshotRequest struct {
	SessionID     string `json:"sessionID"`
	QueueProtocol int    `json:"queueProtocol"`
	PageToken     string `json:"pageToken,omitempty"`
	DonePageToken string `json:"donePageToken,omitempty"`
}

// queueStatusRequest is the queue_status request.
type queueStatusRequest struct {
	SessionID   string   `json:"sessionID"`
	ClientOpIDs []string `json:"clientOpIds"`
	// ReportMissing (optional, default false) asks for a correlated
	// queue_receipt with outcome "missing" per requested clientOpId that has
	// no stored op; omitted, absent ids stay silent (plan 3.1).
	ReportMissing bool `json:"reportMissing,omitempty"`
}

// queueReceiptPayload is the queue_receipt reply (plan 3.1).
type queueReceiptPayload struct {
	SessionID     string `json:"sessionID"`
	ClientOpID    string `json:"clientOpId,omitempty"`
	ItemID        string `json:"itemId,omitempty"`
	Outcome       string `json:"outcome"`
	Error         string `json:"error,omitempty"`
	QueueRevision int64  `json:"queueRevision"`
	QueueProtocol int    `json:"queueProtocol"`
}

// queueMutateRequest is the queue_enqueue/edit/remove/retry request.
type queueMutateRequest struct {
	SessionID      string                `json:"sessionID"`
	ClientOpID     string                `json:"clientOpId"`
	ItemID         string                `json:"itemId,omitempty"`
	ExpectRevision int64                 `json:"expectRevision"`
	Content        string                `json:"content,omitempty"`
	Attachments    []queueWireAttachment `json:"attachments,omitempty"`
}

// queueItemRef is one queue_send item reference.
type queueItemRef struct {
	ItemID         string `json:"itemId"`
	ExpectRevision int64  `json:"expectRevision"`
}

// queueDraft is the queue_send draft.
type queueDraft struct {
	Content     string                `json:"content"`
	Attachments []queueWireAttachment `json:"attachments,omitempty"`
}

// queueSendRequest is the queue_send request.
type queueSendRequest struct {
	SessionID   string         `json:"sessionID"`
	ClientOpID  string         `json:"clientOpId"`
	ItemRefs    []queueItemRef `json:"itemRefs"`
	Draft       *queueDraft    `json:"draft,omitempty"`
	Mode        string         `json:"mode"`
	TargetToken string         `json:"targetToken,omitempty"`
}

// queueHintPayload is the queue_hint event (plan 3.4).
type queueHintPayload struct {
	SessionID     string `json:"sessionID"`
	QueueRevision int64  `json:"queueRevision"`
}

// queueStore builds the policy store for one handler call; the store carries
// only policy, every operation takes the session's own handle.
func queueStore() *queueplan.Store { return queueplan.NewStore(queueplan.DefaultQuota()) }

// queueHandles resolves the session's own database handle (shared store or
// per-tree). read selects the reader; mutations need the writer.
func queueHandles(ctx context.Context, a *appPkg.App, sessionID string, read bool) (*sql.DB, func(), error) {
	return a.BatchOwnerDB(ctx, sessionID, read)
}

// queueGate refuses queue frames on an App that cannot serve them (branch 5
// per-app gate, plan §5.2): the frame is served iff the App is WIRED
// (App.QueueWired -- the reconcile-before-enabling result). A session whose
// rows are tree-resident under the per_tree layout (App.QueueSessionTreeResident,
// the same routed.TreeResident seam the app worker's batch paths use) is
// refused with the machine-readable queue_per_tree_unsupported reason in the
// event payload: the wire serves the shared store only. The pre-handler workspace
// authorization (hub AuthorizeIncoming, then RefuseForeignSession) has
// already run before any queue handler -- and therefore before this gate --
// executes. A wired App keeps READS available so
// already-admitted work stays accessible while it drains, and mutations
// are refused exactly like the rollback window wants; an unwired App is
// refused outright. Mutating frames additionally require the per-connection
// plan-2.0 handshake. It returns true when the frame was answered.
func queueGate(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage, sessionID string, mutate bool) bool {
	if a == nil || !a.QueueWired() {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": sessionID}, "queue wire disabled")
		return true
	}
	if a.QueueSessionTreeResident(ctx, sessionID) {
		c.Reply(msg.ID, wire.EventError, map[string]string{
			"sessionID": sessionID,
			"reason":    "queue_per_tree_unsupported",
		}, "queue wire: per-tree session not supported")
		return true
	}
	if mutate && !c.QueueNegotiated() {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": sessionID}, "queue protocol not negotiated")
		return true
	}
	return false
}

// queueDecode decodes p into out, answering the correlated invalid-payload
// refusal. Returns false when it replied.
func queueDecode(c *hub.Client, msg wire.WSMessage, out any) bool {
	if err := json.Unmarshal(msg.Payload, out); err != nil {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload")
		return false
	}
	return true
}

// queueRevision reads the session's monotonic queue revision (plan 2.1);
// a failed read answers 0 (a stale-looking revision only causes a harmless
// extra snapshot).
func queueRevision(ctx context.Context, h *sql.DB, sessionID string) int64 {
	v, err := db.New(h).SnapshotVersion(ctx, sessionID)
	if err != nil {
		slog.Warn("Queue revision read failed", "session_id", sessionID, "error", err)
		return 0
	}
	return v.SumRevision
}

// queuePageToken marshals a snapshot continuation token; on error it returns
// "" (the client simply re-pages from the head).
// queuePage raises the page budget to an item that does not fit it, so every
// accepted row stays reachable (plan 4.5); that item travels alone.
func queuePage(read func(budget int) (queueplan.SnapshotPage, error)) (queueplan.SnapshotPage, error) {
	budget := 0 // the store's default
	for {
		page, err := read(budget)
		var tooLarge *queueplan.SnapshotTooLargeError
		if !errors.As(err, &tooLarge) || int(tooLarge.Encoded) <= budget {
			return page, err
		}
		budget = int(tooLarge.Encoded)
	}
}

func queuePageToken(t queueplan.SnapshotToken) string {
	b, err := json.Marshal(t)
	if err != nil {
		return ""
	}
	return string(b)
}

// queueItemWireOf maps a store item to the wire shape.
func queueItemWireOf(item queueplan.Item) queueItemWire {
	return queueItemWire{
		ID:          item.ID,
		ClientOpID:  item.ClientOpID,
		Seq:         item.Seq,
		Revision:    item.Revision,
		State:       item.State,
		Content:     item.Payload.Content,
		Attachments: item.Payload.Attachments,
		ExecutionID: item.ExecutionID,
		LastError:   item.LastError,
	}
}

// queueWireAttachments converts the wire attachment list (Data may be nil
// for a staged-sha256 reference, plan 4.2).
func queueWireAttachments(atts []queueWireAttachment) []queueplan.Attachment {
	if len(atts) == 0 {
		return nil
	}
	out := make([]queueplan.Attachment, 0, len(atts))
	for _, a := range atts {
		out = append(out, queueplan.Attachment{
			SHA256:   a.SHA256,
			FileName: a.FileName,
			MimeType: a.MimeType,
			Data:     a.Data,
		})
	}
	return out
}

// queueRefusalOutcome maps a refusal to the wire receipt's outcome/error
// (plan 3.1 names the mismatch failed{reason: op_mismatch}; the other codes
// are the outcome themselves).
func queueRefusalOutcome(r *queueplan.Refusal) (outcome, reason string) {
	if r.Code == queueplan.RefusalOpMismatch {
		return "failed", "op_mismatch"
	}
	return string(r.Code), r.Reason
}

// queueRefusalReply answers a refused mutation with its typed receipt (the
// op's clientOpId, plan 3.1) and, for a CAS loss, a fresh hint so the losing
// tab refreshes (plan 2.1, 3.4).
func queueRefusalReply(ctx context.Context, c *hub.Client, msg wire.WSMessage, sessionID, clientOpID string, r *queueplan.Refusal, h *sql.DB) {
	outcome, reason := queueRefusalOutcome(r)
	revision := queueRevision(ctx, h, sessionID)
	c.Reply(msg.ID, wire.EventQueueReceipt, queueReceiptPayload{
		SessionID:     sessionID,
		ClientOpID:    clientOpID,
		ItemID:        r.ItemID,
		Outcome:       outcome,
		Error:         reason,
		QueueRevision: revision,
		QueueProtocol: queueProtocolV1,
	}, "")
	if r.Code == queueplan.RefusalConflict {
		c.Hub().Broadcast(wire.EventQueueHint, queueHintPayload{SessionID: sessionID, QueueRevision: revision})
	}
}

// queueMutationReply answers an accepted mutation with its receipt and a
// fresh hint (plan 2.1, 3.4). The receipt carries the store's settled
// outcome and the item's last error, never a hardcoded accepted.
func queueMutationReply(ctx context.Context, c *hub.Client, msg wire.WSMessage, sessionID string, res queueplan.Result, h *sql.DB) {
	revision := queueRevision(ctx, h, sessionID)
	c.Reply(msg.ID, wire.EventQueueReceipt, queueReceiptPayload{
		SessionID:     sessionID,
		ClientOpID:    res.Receipt.ClientOpID,
		ItemID:        res.Receipt.ItemID,
		Outcome:       string(res.Receipt.Outcome),
		Error:         res.Item.LastError,
		QueueRevision: revision,
		QueueProtocol: queueProtocolV1,
	}, "")
	c.Hub().Broadcast(wire.EventQueueHint, queueHintPayload{SessionID: sessionID, QueueRevision: revision})
}

// queueDecodeToken unmarshals a page token; "" and "null" are the zero token.
func queueDecodeToken(s string) (queueplan.SnapshotToken, error) {
	var t queueplan.SnapshotToken
	if s == "" || s == "null" {
		return t, nil
	}
	if err := json.Unmarshal([]byte(s), &t); err != nil {
		return t, errors.New("invalid payload: page token")
	}
	return t, nil
}

func handleQueueSnapshot(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueSnapshotRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, false) {
		return
	}
	isProbe := p.QueueProtocol != 0
	if isProbe && p.QueueProtocol != queueProtocolV1 {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, "unsupported queue protocol")
		return
	}
	if !isProbe && !c.QueueNegotiated() {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, "queue protocol not negotiated")
		return
	}
	h, release, err := queueHandles(ctx, a, p.SessionID, true)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	store := queueStore()
	actionableToken, err := queueDecodeToken(p.PageToken)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: page token")
		return
	}
	doneToken, err := queueDecodeToken(p.DonePageToken)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: page token")
		return
	}
	page, err := queuePage(func(budget int) (queueplan.SnapshotPage, error) {
		return store.Snapshot(ctx, h, p.SessionID, actionableToken, budget)
	})
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	done, err := queuePage(func(budget int) (queueplan.SnapshotPage, error) {
		return store.SnapshotDone(ctx, h, p.SessionID, doneToken, budget)
	})
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	items := make([]queueItemWire, 0, len(page.Items))
	for _, it := range page.Items {
		items = append(items, queueItemWireOf(it))
	}
	doneItems := make([]queueItemWire, 0, len(done.Items))
	for _, it := range done.Items {
		doneItems = append(doneItems, queueItemWireOf(it))
	}
	payload := queueStatePayload{
		SessionID:     p.SessionID,
		QueueProtocol: queueProtocolV1,
		Capabilities:  queueCapabilitiesV1(),
		SnapshotEpoch: page.Epoch,
		QueueRevision: page.Revision,
		Items:         items,
		Summary:       page.Summary,
		HasMore:       page.HasMore || page.Restart,
		DoneItems:     doneItems,
		DoneHasMore:   done.HasMore || done.Restart,
	}
	if !page.Restart {
		payload.PageToken = queuePageToken(page.Next)
	}
	if !done.Restart {
		payload.DonePageToken = queuePageToken(done.Next)
	}
	if bridge := a.QueueActiveBridge(); bridge != nil {
		payload.ActiveTarget, _ = bridge.ActiveTarget(p.SessionID)
	}
	// The reply below is the plan-2.0 confirmation; negotiation is sticky
	// per connection.
	c.MarkQueueNegotiated()
	c.Reply(msg.ID, wire.EventQueueState, payload, "")
}

func handleQueueStatus(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueStatusRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, false) {
		return
	}
	h, release, err := queueHandles(ctx, a, p.SessionID, true)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	store := queueStore()
	receipts, err := store.Receipts(ctx, h, p.SessionID, p.ClientOpIDs)
	if err != nil {
		if r, ok := queueplan.RefusalOf(err); ok {
			c.Reply(msg.ID, wire.EventError, nil, r.Error())
			return
		}
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	revision := queueRevision(ctx, h, p.SessionID)
	seen := make(map[string]bool, len(receipts))
	for _, r := range receipts {
		seen[r.ClientOpID] = true
		c.Reply(msg.ID, wire.EventQueueReceipt, queueReceiptPayload{
			SessionID:     p.SessionID,
			ClientOpID:    r.ClientOpID,
			ItemID:        r.ItemID,
			Outcome:       string(r.Outcome),
			QueueRevision: revision,
			QueueProtocol: queueProtocolV1,
		}, "")
	}
	// Correlated by clientOpId, never by reply order: each requested id that
	// the store could not resolve reports itself as missing (opt-in).
	if p.ReportMissing {
		for _, id := range p.ClientOpIDs {
			if seen[id] {
				continue
			}
			c.Reply(msg.ID, wire.EventQueueReceipt, queueReceiptPayload{
				SessionID:     p.SessionID,
				ClientOpID:    id,
				Outcome:       "missing",
				QueueRevision: revision,
				QueueProtocol: queueProtocolV1,
			}, "")
		}
	}
}

func handleQueueEnqueue(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueMutateRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if p.ClientOpID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: clientOpId required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, true) {
		return
	}
	h, release, err := queueHandles(ctx, a, p.SessionID, false)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	res, err := queueStore().Admit(ctx, h, queueplan.Admit{
		SessionID:   p.SessionID,
		ClientOpID:  p.ClientOpID,
		Content:     p.Content,
		Attachments: queueWireAttachments(p.Attachments),
	})
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
	queueKickOnAccept(a, err)
}

// queueMutateResult answers a mutation spine result: refusal receipt, error,
// or the accepted receipt plus hint.
func queueMutateResult(ctx context.Context, c *hub.Client, msg wire.WSMessage, sessionID, clientOpID string, h *sql.DB, res queueplan.Result, err error) {
	if err != nil {
		if r, ok := queueplan.RefusalOf(err); ok {
			queueRefusalReply(ctx, c, msg, sessionID, clientOpID, r, h)
			return
		}
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	queueMutationReply(ctx, c, msg, sessionID, res, h)
}

func handleQueueEdit(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueMutateRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if p.ItemID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: itemId required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, true) {
		return
	}
	h, release, err := queueHandles(ctx, a, p.SessionID, false)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	res, err := queueStore().Edit(ctx, h, queueplan.Edit{
		SessionID:      p.SessionID,
		ClientOpID:     p.ClientOpID,
		ItemID:         p.ItemID,
		ExpectRevision: p.ExpectRevision,
		Content:        p.Content,
	})
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
}

func handleQueueRemove(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueMutateRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if p.ItemID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: itemId required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, true) {
		return
	}
	h, release, err := queueHandles(ctx, a, p.SessionID, false)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	res, err := queueStore().Remove(ctx, h, queueplan.Remove{
		SessionID:      p.SessionID,
		ClientOpID:     p.ClientOpID,
		ItemID:         p.ItemID,
		ExpectRevision: p.ExpectRevision,
	})
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
}

func handleQueueRetry(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueMutateRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if p.ItemID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: itemId required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, true) {
		return
	}
	h, release, err := queueHandles(ctx, a, p.SessionID, false)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	res, err := queueStore().Retry(ctx, h, queueplan.Retry{
		SessionID:      p.SessionID,
		ClientOpID:     p.ClientOpID,
		ItemID:         p.ItemID,
		ExpectRevision: p.ExpectRevision,
	})
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
	queueKickOnAccept(a, err)
}

func handleQueueSend(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p queueSendRequest
	if !queueDecode(c, msg, &p) {
		return
	}
	if p.SessionID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: sessionID required")
		return
	}
	if p.ClientOpID == "" {
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload: clientOpId required")
		return
	}
	if queueGate(ctx, a, c, msg, p.SessionID, true) {
		return
	}
	if p.Mode != "idle" && p.Mode != "interrupt" && p.Mode != "inject" {
		// capActive covers interrupt (branch 6) and inject (branch 7).
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, "queue send: mode "+p.Mode+" requires active-control capability (not negotiated)")
		return
	}
	// A missing active-mode targetToken is the STORE's typed invalid refusal
	// (invalid{target_token_required}) via the receipt spine below — never
	// a bare EventError here.
	h, release, err := queueHandles(ctx, a, p.SessionID, false)
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return
	}
	defer release()
	if p.Mode == "interrupt" {
		queueSendInterrupt(ctx, a, c, msg, p, h)
		return
	}
	if p.Mode == "inject" {
		queueSendInject(ctx, a, c, msg, p, h)
		return
	}
	res, err := queueStore().Send(ctx, h, queueplan.Send{
		SessionID:   p.SessionID,
		ClientOpID:  p.ClientOpID,
		Mode:        p.Mode,
		TargetToken: p.TargetToken,
		Refs:        queueSendRefs(p),
		Draft:       queueSendDraft(p),
	})
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
	queueKickOnAccept(a, err)
}

// queueSendInterrupt is the plan-2.3b interrupt spine, cross-process safe
// with NO local gate: (1) the store commits the reservation + durable
// nonrunnable intent in its own transaction (a missing target token is
// the store's typed invalid refusal, never an EventError); (2) a FRESH
// intent only is CLAIMED — a guarded write inside a held writer
// transaction that re-arms the reservation deadline BEFORE the executor
// signal — and the writer stays held through signal and settlement, so a
// reconciler in any process can never win the row mid-window, while a
// delayed sender whose claim lost settles from its receipt and never
// signals; (3) only a confirmed cancel makes the intent runnable
// (receipt dispatched, refs canceled) and kicks the dispatcher; a stale
// token expires it (receipt expired{generation_gone}, items kept). The
// signal callback itself does no DB IO — nothing under the mailbox lock.
func queueSendInterrupt(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage, p queueSendRequest, h *sql.DB) {
	bridge := a.QueueActiveBridge()
	if bridge == nil {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, "queue send: active control unavailable")
		return
	}
	res, err := queueStore().Interrupt(ctx, h, queueplan.Send{
		SessionID:   p.SessionID,
		ClientOpID:  p.ClientOpID,
		Mode:        p.Mode,
		TargetToken: p.TargetToken,
		Refs:        queueSendRefs(p),
		Draft:       queueSendDraft(p),
	})
	if err != nil {
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
		return
	}
	if !res.Fresh {
		// Replay: the receipt is the settled answer — never re-signal.
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, nil)
		return
	}
	claim, settled, err := queueStore().ClaimInterrupt(ctx, h, p.SessionID, p.ClientOpID)
	if err != nil {
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
		return
	}
	if claim == nil {
		// The claim lost (reconciled/expired elsewhere): settle, no signal.
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, settled, nil)
		return
	}
	outcome, xerr := bridge.InterruptIfCurrent(p.SessionID, p.TargetToken)
	if xerr != nil {
		claim.Abort()
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, xerr.Error())
		return
	}
	if outcome == queuewire.InterruptConfirmed {
		res, err = claim.Confirm(ctx)
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
		queueKickOnAccept(a, err)
		return
	}
	// Deterministically stale before the signal: typed expired — the
	// reservation is released, items kept, no transcript row; the item's
	// last error (generation_gone) rides the wire receipt. No kick: the
	// release restores pending work the periodic scan already covers.
	res, err = claim.Expire(ctx)
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
}

// queueSendInject is the plan-2.3b inject spine (branch 7), with NO local
// gate and NO signal: (1) the store commits the intent — the opaque token
// marker, the retained draft payload and the Phase P-shaped item-ref
// reservation — in one transaction with NO transcript row (a missing
// target token is the store's typed invalid refusal); (2) the session's
// PrepareStep drain is armed idempotently — the REAL consumer consumes the
// intent transactionally, fenced by the exact generation token, and the
// agent layer splices the row through the carried-splice machinery; (3) a
// token that is deterministically stale NOW (the exact reconstruction of
// the bridge) releases the intent immediately: refs restored to pending,
// draft retained in the canceled history, receipt
// expired{generation_gone}. No kick: nothing dispatchable was added —
// the reserved refs leave pending and the release restores them.
func queueSendInject(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage, p queueSendRequest, h *sql.DB) {
	bridge := a.QueueActiveBridge()
	if bridge == nil {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, "queue send: active control unavailable")
		return
	}
	res, err := queueStore().Inject(ctx, h, queueplan.Send{
		SessionID:   p.SessionID,
		ClientOpID:  p.ClientOpID,
		Mode:        p.Mode,
		TargetToken: p.TargetToken,
		Refs:        queueSendRefs(p),
		Draft:       queueSendDraft(p),
	})
	if err != nil {
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
		return
	}
	if !res.Fresh {
		// Replay: the receipt is the settled answer — never re-arm.
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, nil)
		return
	}
	// Arm the consumer BEFORE the validation answer leaves: an accepted
	// intent must be consumable by the live turn's next PrepareStep even
	// if this connection never snapshots again.
	bridge.InstallInjectDrain(p.SessionID)
	outcome, xerr := bridge.InjectIfCurrent(p.SessionID, p.TargetToken)
	if xerr != nil {
		c.Reply(msg.ID, wire.EventError, map[string]string{"sessionID": p.SessionID}, xerr.Error())
		return
	}
	if outcome == queuewire.InterruptStale {
		// Deterministically stale before any consume: typed expired — the
		// reservation is released (release-restore), the draft stays
		// recoverable, no transcript row (plan 2.3b step 3).
		res, err = queueStore().ExpireInject(ctx, h, p.SessionID, p.ClientOpID)
		queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, err)
		return
	}
	queueMutateResult(ctx, c, msg, p.SessionID, p.ClientOpID, h, res, nil)
}

// queueSendRefs maps the wire item refs onto the store request.
func queueSendRefs(p queueSendRequest) []queueplan.ItemRef {
	refs := make([]queueplan.ItemRef, 0, len(p.ItemRefs))
	for _, ref := range p.ItemRefs {
		refs = append(refs, queueplan.ItemRef{ItemID: ref.ItemID, ExpectRevision: ref.ExpectRevision})
	}
	return refs
}

// queueSendDraft maps the wire draft onto the store request.
func queueSendDraft(p queueSendRequest) queueplan.Draft {
	if p.Draft == nil {
		return queueplan.Draft{}
	}
	return queueplan.Draft{
		Content:     p.Draft.Content,
		Attachments: queueWireAttachments(p.Draft.Attachments),
	}
}

// queueKickOnAccept fires the plan-2.2 admission kick after a COMMITTED
// mutation that can create dispatchable work (enqueue/send/retry): the
// wiring App's coalesced scan runs on the pump's own loop instead of
// waiting out the cadence. Refusals write no receipt and mutate no row, so
// they never kick. Edit/remove only reshape pending work and are covered
// by the periodic scan.
func queueKickOnAccept(a *appPkg.App, err error) {
	if err == nil {
		a.QueueKick()
	}
}
