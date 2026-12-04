package codex

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	broker "github.com/36Dge/yijie-agent-host/internal/contracts/marketbrokercontrol"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/markethost"
	hostimage "github.com/36Dge/yijie-agent-host/internal/contracts/mediageneration"
	"github.com/google/uuid"
)

// Review is produced by the owner's worker after validation against the frozen
// upstream schema. Approval and consume_execution subsequently require the
// same immutable identity, arguments digest and turn-bound lease.
func authorizeImageMethod(view wire.MarketApproval, selected string) (bool, error) {
	creation := false
	for _, r := range hostimage.ExpertImageRoutes {
		if string(view.Identity.ServiceId) != r.Service {
			continue
		}
		matches := view.Review.Title == r.Method
		if view.Review.Title == r.Proxy {
			if view.Review.ArgumentsJson == nil || view.Review.SchemaDigest == nil {
				return false, errors.New("image proxy review is incomplete")
			}
			var args struct {
				Method string `json:"toolName"`
			}
			if json.Unmarshal([]byte(*view.Review.ArgumentsJson), &args) != nil || args.Method == "" {
				return false, errors.New("image proxy method unavailable")
			}
			matches = args.Method == r.Method
		}
		if matches {
			creation = true
			if r.Route == selected {
				return true, nil
			}
		}
	}
	if creation {
		return false, errors.New("expert image method not selected")
	}
	return false, nil
}

type marketApprovalCallback struct {
	view      wire.MarketApproval
	scope     broker.ScopeBinding
	operation string
	deciding  bool
}

func marketDecisionExpiry(view wire.MarketApproval) int64 {
	if view.DecisionExpiresAtUnixMs != nil {
		return *view.DecisionExpiresAtUnixMs
	}
	return view.ExpiresAtUnixMs
}

func marketApprovalState(status string) wire.ApprovalState {
	value := wire.ApprovalState(status)
	if value.Validate() != nil {
		return wire.ApprovalStateUnavailable
	}
	return value
}

func (m *Manager) handleMarketElicitation(ctx context.Context, request serverRequest) (serverRequestResult, bool) {
	var p struct {
		ThreadID string          `json:"threadId"`
		TurnID   string          `json:"turnId"`
		Server   string          `json:"serverName"`
		Mode     string          `json:"mode"`
		Meta     json.RawMessage `json:"_meta"`
		Schema   struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		} `json:"requestedSchema"`
	}
	if json.Unmarshal(request.params, &p) != nil || p.Server != marketServerName {
		return serverRequestResult{}, false
	}
	decline := func() (serverRequestResult, bool) {
		return serverRequestResult{respond: true, value: map[string]any{"action": "decline", "content": nil, "_meta": nil}}, true
	}
	var nativeType struct {
		Kind string `json:"codex_approval_kind"`
	}
	if json.Unmarshal(p.Meta, &nativeType) == nil && nativeType.Kind == "mcp_tool_call" {
		return serverRequestResult{}, false
	}
	var registration broker.NativeCallRegistration
	if json.Unmarshal(p.Meta, &registration) == nil && registration.Validate() == nil {
		if !request.exactEnvelope || len(request.params) > broker.MaxFrameBytes || p.Mode != "form" || p.Schema.Type != "object" || p.Schema.Properties == nil || len(p.Schema.Properties) != 0 || len(p.Schema.Required) != 0 {
			return decline()
		}
		return m.registerRuntimeMarketCall(ctx, p.ThreadID, p.TurnID, registration)
	}
	var envelope broker.NativeApprovalEnvelope
	native := json.Unmarshal(p.Meta, &envelope) == nil && envelope.Validate() == nil
	var meta broker.ElicitationMetadata
	if native {
		meta.YijieMarketCallRef = envelope.YijieMarketCallRef
		meta.YijieKind = envelope.YijieKind
	} else if json.Unmarshal(p.Meta, &meta) != nil || meta.YijieKind != "gateway_call_approval" {
		return decline()
	}
	if !m.MarketEnabled() || !request.exactEnvelope || len(request.params) > broker.MaxFrameBytes || p.Mode != "form" || p.Schema.Type != "object" || p.Schema.Properties == nil || len(p.Schema.Properties) != 0 || len(p.Schema.Required) != 0 {
		return decline()
	}
	m.market.mu.Lock()
	state := m.market.turns[p.ThreadID]
	if state == nil || state.closed || state.turn != p.TurnID || state.prepared.Lease == nil {
		m.market.mu.Unlock()
		return decline()
	}
	if native != (state.prepared.NativeApprovalMode != "") {
		m.market.mu.Unlock()
		return decline()
	}
	lease := *state.prepared.Lease
	scope := state.prepared.Scope
	owner := m.market.owner
	m.market.mu.Unlock()
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	pending, err := owner.PendingCall(bounded, broker.PendingCallRequest{SchemaVersion: 1, RequestId: broker.CanonicalId(uuid.NewString()), Method: "pending_call", Payload: broker.PendingCallPayload{Binding: lease.Binding, NativeThreadId: broker.NativeId(p.ThreadID), NativeTurnId: broker.NativeId(p.TurnID), CallRef: meta.YijieMarketCallRef}})
	cancel()
	if err != nil || !reflect.DeepEqual(pending.Data.Identity.Binding, lease.Binding) ||
		pending.Data.Identity.CallRef != meta.YijieMarketCallRef || string(pending.Data.Identity.NativeThreadId) != p.ThreadID || string(pending.Data.Identity.NativeTurnId) != p.TurnID {
		return decline()
	}
	if pending.Data.RemainingTtlMs <= 0 {
		// A denied call has zero execution TTL. Its already-final refusal can
		// still be observed by the matching native Item, never dispatched.
		if native && state.prepared.NativeDispatch && (pending.Data.State == broker.CallStateRejected || pending.Data.State == broker.CallStateCancelled) {
			return m.finishAnsweredMarketCall(ctx, owner, state, pending.Data, envelope)
		}
		return decline()
	}
	if native && (envelope.YijieNativePhase == "stored_session" || envelope.YijieNativePhase == "stored_always" || envelope.YijieNativePhase == "not_stored") {
		return m.recordMarketPersistence(envelope, pending.Data, p.ThreadID, state.prepared.approvalAccounts[pending.Data.Identity.Reference])
	}
	if native && state.prepared.NativeDispatch && terminalDispatchPhase(envelope.YijieNativePhase) && pending.Data.State != broker.CallStatePending {
		return m.finishAnsweredMarketCall(ctx, owner, state, pending.Data, envelope)
	}
	if pending.Data.State != broker.CallStatePending {
		return decline()
	}
	entry := &runtimeApprovalCallback{view: RuntimeApproval{ID: uuid.NewString(), Kind: "mcp_market", Summary: pending.Data.Review.Title, Reason: pending.Data.Review.Summary, Status: "pending"}, threadID: p.ThreadID, turnID: p.TurnID, requestKey: request.idKey, resolve: make(chan string, 1), written: make(chan struct{})}
	view := wire.MarketApproval{ApprovalId: wire.CanonicalId(entry.view.ID), AgentSessionId: lease.Binding.Context.AgentSessionId, Kind: "mcp_market", Revision: pending.Data.Revision, State: wire.ApprovalStatePending, Identity: pending.Data.Identity, Review: pending.Data.Review, ExpiresAtUnixMs: time.Now().UnixMilli() + int64(pending.Data.RemainingTtlMs)}
	if pending.Data.DecisionExpiresAtUnixMs != nil && pending.Data.ExecutionExpiresAtUnixMs != nil {
		a, d := int64(*pending.Data.DecisionExpiresAtUnixMs), int64(*pending.Data.ExecutionExpiresAtUnixMs)
		view.DecisionExpiresAtUnixMs, view.ExecutionExpiresAtUnixMs = &a, &d
		view.ExpiresAtUnixMs = d
	}
	if view.Validate() != nil || marketDecisionExpiry(view) <= time.Now().UnixMilli() {
		return decline()
	}
	if native {
		if string(view.Identity.ServiceId) == "kimi-web" && !state.prepared.WebAllowed {
			return decline()
		}
		key, arguments := nativeMarketScope(view, state.prepared.approvalAccounts[view.Identity.Reference])
		if envelope.YijieNativePhase == "inspect" {
			if _, err := authorizeImageMethod(view, state.prepared.ImageRoute); m.config.BuiltinMediaEnabled && err != nil {
				return decline()
			}
			return marketNativeReply("accept", map[string]any{"scope": key, "title": view.Review.Title, "tool": nativeMarketToolName(view),
				"arguments": arguments, "remainingMs": min(int64(pending.Data.RemainingTtlMs), marketDecisionExpiry(view)-time.Now().UnixMilli())})
		}
		if !sameMarketScopeKey(envelope.YijieScope, key) {
			return decline()
		}
		if envelope.YijieNativePhase == "user" && envelope.Persist != nil {
			if (!state.prepared.NativeDispatch && state.prepared.NativeApprovalMode != "ask") || key == nil {
				return decline()
			}
			view.PersistOptions = envelope.Persist
		}
	}
	if m.config.BuiltinMediaEnabled {
		create, err := authorizeImageMethod(view, state.prepared.ImageRoute)
		if err != nil {
			return decline()
		}
		if create {
			m.market.mu.Lock()
			live := m.market.turns[p.ThreadID]
			allowed := live == state && !live.closed && live.turn == p.TurnID && (live.imageCallRef == "" || live.imageCallRef == string(meta.YijieMarketCallRef))
			if allowed {
				live.imageCallRef = string(meta.YijieMarketCallRef)
			}
			m.market.mu.Unlock()
			if !allowed {
				return decline()
			}
		}
	}
	if native && envelope.YijieNativePhase != "user" {
		return m.applyNativeMarketDecision(ctx, owner, state, envelope, view)
	}
	entry.market = &marketApprovalCallback{view: view, scope: scope}
	if err = m.addRuntimeApproval(entry); err != nil {
		return decline()
	}
	timer := time.NewTimer(time.Until(time.UnixMilli(marketDecisionExpiry(view))))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			m.finishRuntimeApproval(entry, ctx.Err())
			return serverRequestResult{}, true
		case <-timer.C:
			m.permissionCallbacks.mu.Lock()
			waiting := entry.market.view.ExecutionExpiresAtUnixMs != nil && (entry.market.deciding || entry.decision != "")
			executionEnd := entry.market.view.ExpiresAtUnixMs
			m.permissionCallbacks.mu.Unlock()
			if waiting && time.Now().UnixMilli() < executionEnd {
				timer.Reset(time.Until(time.UnixMilli(executionEnd)))
				continue
			}
			m.finishRuntimeApproval(entry, errors.New("market approval expired"))
			return decline()
		case decision := <-entry.resolve:
			action := "decline"
			var content any
			var responseMeta any
			if decision == "approve_session" || decision == "approve_always" {
				action = "accept"
				content = map[string]any{}
				persist := "session"
				if decision == "approve_always" {
					persist = "always"
				}
				responseMeta = map[string]string{"persist": persist}
			} else if decision == "approve_once" {
				action = "accept"
				content = map[string]any{}
			} else if decision == "cancel" {
				action = "cancel"
			}
			if native {
				content = nil // Native message-only approvals carry the choice in action and _meta.
			}
			return serverRequestResult{respond: true, value: map[string]any{"action": action, "content": content, "_meta": responseMeta}, onResponseWritten: func(e error) { m.finishRuntimeApproval(entry, e) }}, true
		}
	}
}

func (m *Manager) ListMarketApprovals(thread string) []wire.MarketApproval {
	c := &m.permissionCallbacks
	c.mu.Lock()
	defer c.mu.Unlock()
	views := make([]wire.MarketApproval, 0)
	for _, entry := range c.entries {
		if entry.threadID == thread && entry.market != nil {
			view := entry.market.view
			if view.State == wire.ApprovalStatePending && !entry.market.deciding && entry.decision == "" && time.Now().UnixMilli() >= marketDecisionExpiry(view) {
				view.State = wire.ApprovalStateExpired
			}
			views = append(views, view)
		}
	}
	return views
}

func (m *Manager) DecideMarketApproval(ctx context.Context, thread string, input wire.ApprovalDecidePayload) (wire.MarketApproval, error) {
	c := &m.permissionCallbacks
	c.mu.Lock()
	var entry *runtimeApprovalCallback
	for _, candidate := range c.entries {
		if candidate.threadID == thread && candidate.view.ID == string(input.ApprovalId) && candidate.market != nil {
			entry = candidate
			break
		}
	}
	if entry == nil {
		c.mu.Unlock()
		return wire.MarketApproval{}, errors.New("market approval not found")
	}
	value := entry.market
	switch input.Decision {
	case broker.DecisionApproveOnce, broker.DecisionCancel, broker.DecisionReject:
	case broker.DecisionApproveSession, broker.DecisionApproveAlways:
		scope := "session"
		if input.Decision == broker.DecisionApproveAlways {
			scope = "always"
		}
		if value.view.PersistOptions == nil || !slices.Contains(*value.view.PersistOptions, scope) {
			c.mu.Unlock()
			return wire.MarketApproval{}, errors.New("market scope was not offered")
		}
	default:
		c.mu.Unlock()
		return wire.MarketApproval{}, errors.New("not a user decision")
	}

	if value.view.DecisionId != nil {
		if *value.view.DecisionId != input.DecisionId || value.view.Decision == nil || *value.view.Decision != input.Decision || value.operation != string(input.OperationId) {
			c.mu.Unlock()
			return wire.MarketApproval{}, errors.New("market approval decision conflict")
		}
		c.mu.Unlock()
		select {
		case <-entry.written:
			c.mu.Lock()
			defer c.mu.Unlock()
			return value.view, entry.writtenErr
		case <-ctx.Done():
			return wire.MarketApproval{}, ctx.Err()
		}
	}
	if value.deciding || value.view.State != wire.ApprovalStatePending || value.view.Revision != input.ExpectedRevision || value.view.Identity.CallRef != input.CallRef || value.view.AgentSessionId != input.AgentSessionId || value.scope.OwnerUserId != input.Scope.OwnerUserId || value.scope.TenantId != input.Scope.TenantId || value.scope.NativeProcessEpoch != input.Scope.NativeProcessEpoch || value.scope.AuthorizationRevision != input.Scope.AuthorizationRevision || time.Now().UnixMilli() >= marketDecisionExpiry(value.view) || c.activeTurns[thread] != entry.turnID {
		c.mu.Unlock()
		return wire.MarketApproval{}, errors.New("market approval unavailable")
	}
	value.deciding = true
	identity := value.view.Identity
	c.mu.Unlock()
	owner, err := m.MarketOwner()
	if err == nil {
		var response broker.DecideCallResponse
		response, err = owner.DecideCall(ctx, broker.DecideCallRequest{SchemaVersion: 1, RequestId: broker.CanonicalId(uuid.NewString()), Method: "decide_call", Payload: broker.DecideCallPayload{OperationId: input.OperationId, Identity: identity, ExpectedRevision: input.ExpectedRevision, ApprovalRef: input.ApprovalId, DecisionId: input.DecisionId, Decision: input.Decision}})
		if err == nil && (!reflect.DeepEqual(response.Data.Identity, identity) || response.Data.DecisionId == nil || *response.Data.DecisionId != input.DecisionId || response.Data.Decision == nil || *response.Data.Decision != input.Decision) {
			err = errors.New("market decision correlation unavailable")
		}
		if err == nil {
			c.mu.Lock()
			value.view.Revision = response.Data.Revision
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	value.deciding = false
	if err != nil {
		c.mu.Unlock()
		return wire.MarketApproval{}, err
	}
	value.operation = string(input.OperationId)
	decisionID, decision := input.DecisionId, input.Decision
	value.view.DecisionId = &decisionID
	value.view.Decision = &decision
	if entry.view.Status != "pending" {
		c.mu.Unlock()
		return wire.MarketApproval{}, errors.New("market callback already ended")
	}
	native := string(input.Decision)
	entry.decision = native
	entry.resolve <- native
	c.mu.Unlock()
	select {
	case <-entry.written:
		c.mu.Lock()
		defer c.mu.Unlock()
		return value.view, entry.writtenErr
	case <-ctx.Done():
		return wire.MarketApproval{}, ctx.Err()
	}
}
