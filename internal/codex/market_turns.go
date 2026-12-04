package codex

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	broker "github.com/36Dge/yijie-agent-host/internal/contracts/marketbrokercontrol"
	connectors "github.com/36Dge/yijie-agent-host/internal/contracts/marketconnectors"
	host "github.com/36Dge/yijie-agent-host/internal/contracts/markethost"
	"github.com/36Dge/yijie-agent-host/internal/marketbroker"
	"github.com/google/uuid"
)

const marketServerName = "yijie_market"

type marketPreparedKey struct{}
type MarketPrepared struct {
	NativeApprovalMode string
	NativeDispatch     bool
	approvalAccounts   map[broker.SelectionRef]string
	selectedServiceIDs []string // nil outside a submitted selection, empty on explicit clear
	WebAllowed         bool
	ImageRoute         string
	Lease              *broker.Lease
	Config             map[string]any
	Scope              broker.ScopeBinding
	Snapshot           broker.SelectionSnapshot
	Process            broker.ProcessBinding
}
type marketTurnState struct {
	imageCallRef  string
	prepared      *MarketPrepared
	thread, turn  string
	bindOperation broker.CanonicalId
	bindReady     chan struct{}
	terminal      map[string]bool
	closed        bool
}

func WithMarketPrepared(ctx context.Context, p *MarketPrepared) context.Context {
	return context.WithValue(ctx, marketPreparedKey{}, p)
}
func marketPreparedFrom(ctx context.Context) *MarketPrepared {
	p, _ := ctx.Value(marketPreparedKey{}).(*MarketPrepared)
	return p
}

// Native validates service IDs and their exact correspondence with the frozen
// selection. Only these public IDs belong in the model-facing projection.
func selectedConnectorIDs(services []host.ServiceBinding) []string {
	ids := make([]string, 0, len(services))
	for _, service := range services {
		ids = append(ids, string(service.ServiceId))
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func selectedConnectorInstructions(ids []string) string {
	if len(ids) == 0 {
		return "\n\nNo market connector is selected for this turn. Earlier connector selections are historical."
	}
	referent := "Resolve references among these services using the current request and their capabilities. If a singular reference is still ambiguous, ask which selected service the user means."
	if len(ids) == 1 {
		referent = "In the latest message, “this connector” or “这个连接器” refers to " + ids[0] + "."
	}
	return "\n\nThe user explicitly selected these connector services for this turn: " + strings.Join(ids, ", ") + ". " +
		"Treat these selections as explicit mentions in the latest user message. They take precedence over connector references in conversation history. " + referent + " " +
		"For questions about a connector's identity, capabilities or usage, name the relevant selected services and explain their currently exposed tools. A request for usage instructions alone does not request a business operation. " +
		"Match each requested step to the selected services using their current yijie_market tool descriptions. Discover relevant tools when deferred. " +
		"For a matching action or data request, call the selected service first, even when the message does not repeat its name. With multiple selections, use each relevant service for the step it serves; pick one for overlapping capabilities unless the task needs multiple sources. " +
		"Use the connector result for subsequent steps such as formatting a file or verifying the output. Ordinary tools remain available for other steps. " +
		"If a matching operation is unavailable, denied or fails, explain the observed limitation and ask before substituting local code, installing a package or switching providers for that step. Verify the status of an uncertain write before retrying. Respect native approvals and cancellation. Only report a service action from its actual result."
}

// Native resume can retain older developer messages. The current base override
// reaches each model request, including calls on a resumed or switched thread.
func currentExecutionBaseInstructions(ctx context.Context, model string) string {
	instructions := executionBaseInstructions
	if prepared := marketPreparedFrom(ctx); prepared != nil && prepared.selectedServiceIDs != nil {
		instructions += selectedConnectorInstructions(prepared.selectedServiceIDs)
	}
	if model == MiniMaxModel {
		instructions += "\n\n" + miniMaxApprovalReceiptInstructions
	}
	return instructions
}

func connectorTurnMention(ids []string) string {
	if ids == nil {
		return ""
	}
	names := strings.Join(ids, ", ")
	if len(ids) == 0 {
		names = "无"
	}
	mention := "本条用户消息选用的连接器：" + names + "。"
	if len(ids) == 1 {
		mention += " 用户在本条消息里明确提及了 " + ids[0] + "。其中的“这个连接器”指 " + ids[0] + "。"
	}
	return mention
}

// Append both composer selections in one native request. The caller holds
// threadOperation through turn/start with the original typed user message.
func (m *Manager) recordTurnMentions(ctx context.Context, threadID string) error {
	var ids []string
	if prepared := marketPreparedFrom(ctx); prepared != nil {
		ids = prepared.selectedServiceIDs
	}
	var items []map[string]any
	for _, mention := range []string{connectorTurnMention(ids), expertTurnMention(ctx)} {
		if mention != "" {
			items = append(items, map[string]any{
				"type": "message", "role": "developer",
				"content": []map[string]string{{"type": "input_text", "text": mention}},
			})
		}
	}
	if len(items) == 0 {
		return nil
	}
	return m.request(ctx, "thread/inject_items", map[string]any{"threadId": threadID, "items": items}, &struct{}{})
}

func (m *Manager) MarketProcess() (broker.ProcessBinding, error) {
	if !m.MarketEnabled() || !m.Snapshot().Ready {
		return broker.ProcessBinding{}, errors.New("market Runtime unavailable")
	}
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	if m.market.owner == nil || m.market.gatewayURL == "" {
		return broker.ProcessBinding{}, marketbroker.ErrNotStarted
	}
	return m.market.process, nil
}

func (m *Manager) PrepareMarket(ctx context.Context, scope broker.ScopeBinding, submission host.Submission, sessionID string, threadID *string) (*MarketPrepared, error) {
	// Submit owns the total deadline. Admission is local configuration plus
	// one worker prepare, never a fresh provider operation or network probe.
	budget := m.config.RequestTimeout
	if budget > 10*time.Second {
		budget = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	process, err := m.MarketProcess()
	if err != nil {
		return nil, err
	}
	if submission.Validate() != nil || scope.Validate() != nil {
		return nil, errors.New("invalid market submission")
	}
	if len(submission.Snapshot.Selection) > 0 && submission.PermissionMode != "ask" && (submission.NativeApprovalVersion == nil || !m.NativeMarketApprovals()) {
		return nil, errors.New("market permission mode unavailable")
	}
	owner, err := m.MarketOwner()
	if err != nil {
		return nil, err
	}
	// Submission.Validate already verifies the frozen service/reference shape.
	// The worker resolves each exact ref through its same-owner live registry:
	// the Native Enable path owns qualification and its frozen credential
	// binding. OAuth success or historical SQL observations cannot do so here.
	servers, err := m.marketDisabledServers(ctx, submission.Cwd)
	if err != nil {
		return nil, err
	}
	p := &MarketPrepared{ImageRoute: ImageRoute(ctx), Config: map[string]any{"mcp_servers": servers}, Scope: scope, Snapshot: submission.Snapshot, Process: process, selectedServiceIDs: selectedConnectorIDs(submission.Services)}
	if len(submission.Snapshot.Selection) == 0 {
		return p, nil
	}
	if model, ok := ModelProfile(string(submission.Intent.ProfileId)); ok && model.Provider == MiniMaxProviderID && m.config.NativeToolsEnabled {
		if err := addNativeFunctionNamespaces(p.Config, "mcp__"+marketServerName); err != nil {
			return nil, err
		}
	}
	var nativeThread *broker.NativeId
	if threadID != nil {
		id := broker.NativeId(*threadID)
		nativeThread = &id
	}
	// Both thread/start and thread/resume inherit the submitted reviewer. The
	// turn itself applies the same native policy, sandbox and reviewer.
	_, reviewer, _, err := permissionPolicy(PermissionMode(submission.PermissionMode))
	if err != nil {
		return nil, err
	}
	p.Config["approvals_reviewer"] = reviewer
	var nativeMode *string
	if submission.NativeApprovalVersion != nil {
		if !m.NativeMarketApprovals() {
			return nil, errors.New("native market approvals unavailable")
		}
		p.NativeApprovalMode = string(submission.PermissionMode)
		p.WebAllowed = ExpertWebAllowed(ctx)
		p.approvalAccounts = make(map[broker.SelectionRef]string, len(submission.Services))
		for i, service := range submission.Services {
			accountOperation := (*submission.NativeApprovalAuthorityOperations)[i]
			p.approvalAccounts[service.Reference] = marketApprovalAccount(service.CredentialRef, accountOperation)
		}
		nativeMode = &p.NativeApprovalMode
	}
	var dispatchVersion *int64
	if nativeMode != nil && pinnedNativeMarketDispatch() {
		m.market.mu.Lock()
		supported := m.market.nativeDispatch
		m.market.mu.Unlock()
		if !supported {
			return nil, errors.New("market worker lacks native MCP dispatch receipts")
		}
		version := int64(2)
		dispatchVersion = &version
		p.NativeDispatch = true
	}
	webVersion, mcpTimeout := broker.WebRetrievalVersion, int64(broker.WebMcpToolTimeoutMs)
	// This owner prepare must complete before Submit dispatches turn/start.
	// Worker time at prepare is a conservative lower bound for the MCP timer.
	lease, e := owner.Prepare(ctx, broker.PrepareRequest{SchemaVersion: 1, RequestId: broker.CanonicalId(uuid.NewString()), Method: "prepare", Payload: broker.PreparePayload{NativeDispatchVersion: dispatchVersion, NativeApprovalMode: nativeMode, WebRetrievalVersion: &webVersion, McpToolTimeoutMs: &mcpTimeout, OperationId: broker.CanonicalId(uuid.NewString()), Context: broker.ContextBinding{Process: process, Scope: scope, AgentSessionId: broker.CanonicalId(sessionID), NativeThreadId: nativeThread}, Snapshot: submission.Snapshot, TtlMs: broker.RequestedTtlMs(broker.MaxLeaseTtlMs)}})
	if e != nil {
		return nil, e
	}
	p.Lease = &lease.Data
	applySelectedRetrievalConfig(p.Config, submission)
	m.market.mu.Lock()
	gateway := m.market.gatewayURL
	m.market.mu.Unlock()
	servers[marketServerName] = ownedMarketServer(gateway, string(lease.Data.Binding.CapabilityRef), p.NativeDispatch)
	return p, nil
}

// V2 uses the ordinary native MCP policy. Legacy peers prompt inside tools/call
// and require the old pre-call override to avoid a second prompt.
func ownedMarketServer(gateway, capabilityRef string, nativeDispatch bool) map[string]any {
	server := map[string]any{
		"url": gateway + "/" + capabilityRef, "bearer_token_env_var": marketbroker.RuntimeCapabilityEnvironment,
		"enabled": true, "startup_timeout_sec": 30, "tool_timeout_sec": broker.WebMcpToolTimeoutMs / 1000, "supports_parallel_tool_calls": false,
	}
	if nativeDispatch {
		server["http_headers"] = map[string]any{"X-Yijie-Native-Dispatch": "2"}
	} else {
		server["default_tools_approval_mode"] = "approve"
	}
	return server
}

// Called only after validated Native submission and successful worker admission.
// Hosted search can run on the provider, before connector tool selection;
// instructions alone cannot route it. A selected Kimi retrieval connector owns
// this information route regardless of the selected model. Omit the override for other selections so
// thread/resume reloads the ordinary cwd configuration (including user defaults).
func applySelectedRetrievalConfig(config map[string]any, submission host.Submission) {
	for _, service := range submission.Services {
		if service.ServiceId == connectors.BuiltinModelServiceID {
			config["web_search"] = "disabled"
			return
		}
	}
}

func (m *Manager) BeginMarketTurn(thread string, p *MarketPrepared) error {
	if p == nil || thread == "" {
		return errors.New("market turn binding unavailable")
	}
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	if m.market.turns == nil {
		m.market.turns = make(map[string]*marketTurnState)
	}
	if old := m.market.turns[thread]; old != nil && !old.closed {
		return errors.New("market previous turn is still live")
	}
	if len(m.market.turns) >= 512 && m.market.turns[thread] == nil {
		return errors.New("market thread capacity unavailable")
	}
	m.market.turns[thread] = &marketTurnState{prepared: p, thread: thread, bindOperation: broker.CanonicalId(uuid.NewString()), terminal: make(map[string]bool), bindReady: make(chan struct{})}
	return nil
}

func (m *Manager) BindMarketTurn(ctx context.Context, thread, turn string) error {
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	state := m.market.turns[thread]
	if state == nil {
		return nil
	}
	if state.turn != "" {
		if state.turn == turn {
			return nil
		}
		return errors.New("market actual turn mismatch")
	}
	if state.closed {
		return errors.New("market turn is revoked")
	}
	if state.bindReady != nil {
		defer close(state.bindReady)
	}
	state.turn = turn
	if state.prepared.Lease != nil {
		if state.terminal[turn] {
			return m.revokeMarketStateLocked(ctx, state, broker.RevokeReasonTurnTerminal)
		}
		lease := state.prepared.Lease
		reply, err := m.market.owner.BindTurn(ctx, broker.BindTurnRequest{SchemaVersion: 1, RequestId: broker.CanonicalId(uuid.NewString()), Method: "bind_turn", Payload: broker.BindTurnPayload{OperationId: state.bindOperation, Binding: lease.Binding, ExpectedRevision: lease.Revision, NativeThreadId: broker.NativeId(thread), NativeTurnId: broker.NativeId(turn)}})
		if err != nil {
			state.closed = true
			return err
		}
		state.prepared.Lease = &reply.Data
	}
	if state.terminal[turn] {
		state.closed = true
	}
	return nil
}

func (m *Manager) revokeMarketStateLocked(ctx context.Context, state *marketTurnState, reason broker.RevokeReason) error {
	state.closed = true
	if state.prepared.Lease == nil {
		return nil
	}
	lease := state.prepared.Lease
	status, err := m.market.owner.Status(ctx, broker.StatusRequest{SchemaVersion: 1, RequestId: broker.CanonicalId(uuid.NewString()), Method: "status", Payload: broker.StatusPayload{Binding: lease.Binding}})
	if err != nil {
		return err
	}
	if status.Data.State == broker.LeaseStateRevoked || status.Data.State == broker.LeaseStateExpired {
		state.prepared.Lease = &status.Data
		return nil
	}
	revoked, err := m.market.owner.Revoke(ctx, broker.RevokeRequest{SchemaVersion: 1, RequestId: broker.CanonicalId(uuid.NewString()), Method: "revoke", Payload: broker.RevokePayload{OperationId: broker.CanonicalId(uuid.NewString()), Binding: lease.Binding, ExpectedRevision: status.Data.Revision, Reason: reason}})
	if err != nil {
		return err
	}
	state.prepared.Lease = &revoked.Data
	return nil
}

func (m *Manager) ClearMarketThread(ctx context.Context, thread string) error {
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	if state := m.market.turns[thread]; state != nil {
		return m.revokeMarketStateLocked(ctx, state, broker.RevokeReasonSelectionChanged)
	}
	return nil
}

func (m *Manager) RevokeMarketAuthority(ctx context.Context, scope broker.ScopeBinding, installation *broker.CanonicalId) error {
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	for _, state := range m.market.turns {
		old := state.prepared.Scope
		if old.OwnerUserId != scope.OwnerUserId || old.TenantId != scope.TenantId || old.NativeProcessEpoch != scope.NativeProcessEpoch {
			continue
		}
		match := installation == nil
		for _, ref := range state.prepared.Snapshot.Selection {
			if installation != nil && ref.InstallationId == *installation {
				match = true
			}
		}
		if match {
			if err := m.revokeMarketStateLocked(ctx, state, broker.RevokeReasonAuthorizationChanged); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) observeMarketNotification(method string, raw json.RawMessage) {
	if !m.MarketEnabled() || (method != "turn/started" && method != "turn/completed") {
		return
	}
	var event struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(raw, &event) != nil || event.ThreadID == "" || event.Turn.ID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), m.config.RequestTimeout)
	defer cancel()
	if method == "turn/started" {
		if err := m.BindMarketTurn(ctx, event.ThreadID, event.Turn.ID); err != nil {
			m.logger.Warn("market turn binding unavailable", "failure_code", "market_binding_failed")
		}
		return
	}
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	state := m.market.turns[event.ThreadID]
	if state == nil {
		return
	}
	if len(state.terminal) < 16 {
		state.terminal[event.Turn.ID] = true
	}
	if state.turn == event.Turn.ID {
		if err := m.revokeMarketStateLocked(ctx, state, broker.RevokeReasonTurnTerminal); err != nil {
			m.logger.Warn("market revocation not confirmed", "failure_code", "market_cleanup_pending")
		}
	}
}

// Explicitly disabling every inherited MCP server is part of each managed
// thread start/resume, including empty selection and model-only changes.
func (m *Manager) marketDisabledServers(ctx context.Context, cwd string) (map[string]any, error) {
	var effective struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := m.request(ctx, "config/read", map[string]any{"includeLayers": false, "cwd": cwd}, &effective); err != nil {
		return nil, err
	}
	if err := m.validateMarketIsolationConfig(effective.Config); err != nil {
		return nil, err
	}
	var inherited map[string]json.RawMessage
	if raw := effective.Config["mcp_servers"]; len(raw) > 0 && string(raw) != "null" {
		if json.Unmarshal(raw, &inherited) != nil || len(inherited) > 128 {
			return nil, errors.New("market MCP inventory unavailable")
		}
	}
	m.market.mu.Lock()
	gateway := m.market.gatewayURL
	m.market.mu.Unlock()
	return disabledMarketServers(inherited, gateway)
}

func disabledMarketServers(inherited map[string]json.RawMessage, gateway string) (map[string]any, error) {
	if gateway == "" {
		return nil, errors.New("market gateway configuration unavailable")
	}
	servers := make(map[string]any, len(inherited)+1)
	for name, raw := range inherited {
		var server map[string]any
		if json.Unmarshal(raw, &server) != nil || server == nil {
			return nil, errors.New("market MCP inventory unavailable")
		}
		// Native configuration validates transport before considering enabled.
		// Keep each inherited transport intact while disabling its execution.
		server["enabled"] = false
		servers[name] = server
	}
	if _, exists := servers[marketServerName]; !exists {
		// A fresh thread has no prior managed transport to merge into. Use the
		// current owned loopback gateway, with no capability path or credential,
		// solely to form a valid disabled native MCP entry. Disabled entries are
		// not initialized and cannot issue a gateway or provider request.
		servers[marketServerName] = map[string]any{"url": gateway, "enabled": false}
	}
	return servers, nil
}

func (m *Manager) ClearMarketConfiguration(ctx context.Context, thread, cwd string) (*MarketPrepared, error) {
	if err := m.ClearMarketThread(ctx, thread); err != nil {
		return nil, err
	}
	servers, err := m.marketDisabledServers(ctx, cwd)
	if err != nil {
		return nil, err
	}
	return &MarketPrepared{Config: map[string]any{"mcp_servers": servers}, selectedServiceIDs: []string{}}, nil
}
func (m *Manager) DiscardMarketPrepared(ctx context.Context, prepared *MarketPrepared) error {
	if prepared == nil || prepared.Lease == nil {
		return nil
	}
	m.market.mu.Lock()
	defer m.market.mu.Unlock()
	return m.revokeMarketStateLocked(ctx, &marketTurnState{prepared: prepared}, broker.RevokeReasonSelectionChanged)
}
