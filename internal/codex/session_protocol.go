package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	broker "github.com/36Dge/yijie-agent-host/internal/contracts/marketbrokercontrol"
	hostimage "github.com/36Dge/yijie-agent-host/internal/contracts/runtimehostimages"
)

const (
	maxTurnInputBytes      = 1 << 20
	maxTurnV2InputCount    = 16
	maxImageDataURLBytes   = 13981039
	maxApprovalReasonBytes = 512

	RuntimeMethodThreadResume                = "thread/resume"
	RuntimeMethodThreadStart                 = "thread/start"
	RuntimeMethodThreadDelete                = "thread/delete"
	RuntimeNotificationThreadDeleted         = "thread/deleted"
	RuntimeMethodTurnInterrupt               = "turn/interrupt"
	RuntimeMethodTurnStart                   = "turn/start"
	RuntimeMethodDynamicToolCall             = "item/tool/call"
	RuntimeMethodCommandApproval             = "item/commandExecution/requestApproval"
	RuntimeNotificationServerRequestResolved = "serverRequest/resolved"
	DynamicToolGenerateImage                 = "generate_image"
	SessionApprovalPolicy                    = "never"
	SessionApprovalPolicyOnRequest           = "on-request"
	SessionSandbox                           = "read-only"
)

const feat137ManagedInstructions = "Runtime Baseline 2 is read-only for workspace and operating-system actions. Run exactly one command through exec_command with cmd set exactly to git rev-parse --is-inside-work-tree, the default login-shell setting, and sandbox_permissions=use_default. The Host-managed exec policy will request approval without elevating permissions; never use require_escalated or add a justification. Do not run or request any other command, network access, file change, additional permission, policy amendment, explicit shell wrapper, pipe, redirect, environment assignment, or unsandboxed execution."

const feat137D4DeterministicManagedInstructions = "Runtime Baseline 2 is in the explicit FEAT-137 D4 deterministic approval profile. Call the zero-argument exec_command tool exactly once with an empty JSON object. Runtime owns the fixed read-only action and use_default sandbox permissions; do not provide command, cwd, shell, permission, justification, or any other parameter. Do not call or request any other tool, command, network access, file change, additional permission, policy amendment, or unsandboxed execution, and do not retry the tool call."

var sessionRuntimeMethods = []string{
	RuntimeMethodThreadResume,
	RuntimeMethodThreadStart,
	RuntimeMethodTurnInterrupt,
	RuntimeMethodTurnStart,
}

func SupportedV2RuntimeMethods() []string {
	return []string{RuntimeMethodThreadDelete}
}

func SupportedSessionRuntimeMethods() []string {
	return append([]string(nil), sessionRuntimeMethods...)
}

type clientUserMessageIDKey struct{}

// This native field correlates UI input. It is not a Runtime idempotency key or Item ID.
func WithClientUserMessageID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, clientUserMessageIDKey{}, id)
}
func clientUserMessageID(ctx context.Context) string {
	value, _ := ctx.Value(clientUserMessageIDKey{}).(string)
	return value
}

type NotificationHandler func(method string, params json.RawMessage)

type DynamicToolCall struct {
	ThreadID  string
	TurnID    string
	CallID    string
	Tool      string
	Arguments json.RawMessage
}

type DynamicToolResult struct {
	Success bool
	Text    string
}

type DynamicToolHandler func(context.Context, DynamicToolCall) DynamicToolResult

type CommandApprovalRequest struct {
	RuntimeGeneration  string
	RequestIDKey       string
	ThreadID           string
	TurnID             string
	ItemID             string
	StartedAtMS        int64
	SandboxPermissions string
	Command            string
	CommandActions     []CommandApprovalAction
	Cwd                string
	EnvironmentID      *string
}

type CommandApprovalAction struct {
	Type    string
	Command string
}

type CommandApprovalResult struct {
	Respond  bool
	Decision string
}

type CommandApprovalResolved struct {
	RuntimeGeneration string
	RequestIDKey      string
	ThreadID          string
}

type CommandApprovalResponseWriteResult struct {
	RuntimeGeneration string
	RequestIDKey      string
	ThreadID          string
	Succeeded         bool
}

type CommandApprovalHandler interface {
	HandleCommandApproval(context.Context, CommandApprovalRequest) CommandApprovalResult
	HandleCommandApprovalResponseWritten(CommandApprovalResponseWriteResult)
	HandleCommandApprovalResolved(CommandApprovalResolved)
	HandleCommandApprovalGenerationClosed(string)
}

type dynamicToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func imageGenerationToolSpec() dynamicToolSpec {
	return dynamicToolSpec{
		Name:        DynamicToolGenerateImage,
		Description: "Generate one new real image from text, or generate one new image based on the current turn's single character reference. This is not a general image-editing or image-analysis tool.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"prompt":       map[string]any{"type": "string", "minLength": 1, "maxLength": 1500},
				"mode":         map[string]any{"type": "string", "enum": []string{"text_to_image", "subject_reference"}},
				"aspect_ratio": map[string]any{"type": "string", "enum": []string{"1:1", "16:9", "4:3", "3:2", "2:3", "3:4", "9:16", "21:9"}},
			},
			"required":             []string{"prompt", "mode"},
			"additionalProperties": false,
		},
	}
}

type ThreadInfo struct {
	ReasoningEffort string
	ID              string
	RuntimeSession  string
	Model           string
	ModelProvider   string
	Turns           []TurnInfo
}

type TurnInfo struct {
	ID     string
	Status string
}

type UserInput struct {
	kind      string
	text      string
	imageURL  string
	skillName string
	skillPath string
}

func TextUserInput(text string) (UserInput, error) {
	if strings.TrimSpace(text) == "" {
		return UserInput{}, errors.New("Runtime text input is required")
	}
	if len(text) > maxTurnInputBytes {
		return UserInput{}, fmt.Errorf("Runtime text input exceeds %d bytes", maxTurnInputBytes)
	}
	return UserInput{kind: "text", text: text}, nil
}

func ImageUserInput(dataURL string) (UserInput, error) {
	if len(dataURL) == 0 || len(dataURL) > maxImageDataURLBytes ||
		!strings.HasPrefix(dataURL, "data:image/") {
		return UserInput{}, errors.New("Runtime image input is invalid")
	}
	return UserInput{kind: "image", imageURL: dataURL}, nil
}

func (input UserInput) wireValue() (map[string]any, error) {
	switch input.kind {
	case "text":
		if _, err := TextUserInput(input.text); err != nil {
			return nil, err
		}
		return map[string]any{"type": "text", "text": input.text}, nil
	case "image":
		if _, err := ImageUserInput(input.imageURL); err != nil {
			return nil, err
		}
		return map[string]any{"type": "image", "url": input.imageURL}, nil
	case "skill":
		value := map[string]any{"type": "skill", "name": input.skillName, "path": input.skillPath}
		if err := validateNativeSkillInput(value); err != nil {
			return nil, err
		}
		return value, nil
	default:
		return nil, errors.New("Runtime user input kind is unsupported")
	}
}

type threadWire struct {
	Cwd       string     `json:"cwd"`
	ID        string     `json:"id"`
	SessionID string     `json:"sessionId"`
	Turns     []turnWire `json:"turns"`
}

type turnWire struct {
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Items  []json.RawMessage `json:"items"`
	Error  json.RawMessage   `json:"error"`
}

type threadResponse struct {
	ActiveProfile *struct {
		ID      string  `json:"id"`
		Extends *string `json:"extends"`
	} `json:"activePermissionProfile"`
	ReasoningEffort   string          `json:"reasoningEffort"`
	Thread            threadWire      `json:"thread"`
	Model             string          `json:"model"`
	ModelProvider     string          `json:"modelProvider"`
	ApprovalPolicy    string          `json:"approvalPolicy"`
	ApprovalsReviewer string          `json:"approvalsReviewer"`
	Sandbox           json.RawMessage `json:"sandbox"`
}

type turnStartResponse struct {
	Turn turnWire `json:"turn"`
}

type readOnlySandboxPolicy struct {
	Type          string `json:"type"`
	NetworkAccess bool   `json:"networkAccess"`
}

func (m *Manager) sessionApprovalPolicy() string {
	if m.config.CommandApprovalEnabled {
		return SessionApprovalPolicyOnRequest
	}
	return SessionApprovalPolicy
}

type turnPermissions struct {
	ApprovalPolicy    *string `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer *string `json:"approvalsReviewer,omitempty"`
	SandboxPolicy     any     `json:"sandboxPolicy,omitempty"`
}

func (m *Manager) turnPermissions(ctx context.Context) (turnPermissions, error) {
	if m.config.PersonalAccount {
		policy, reviewer, selected := personalMode(ctx)
		if !selected {
			return turnPermissions{}, nil
		}
		mode := ctx.Value(permissionContextKey{}).(PermissionMode)
		if err := m.ValidatePermissionMode(mode); err != nil {
			return turnPermissions{}, err
		}
		// Keep the account's named filesystem profile. A turn may change its
		// approval reviewer, but cannot widen access outside the chosen root.
		return turnPermissions{ApprovalPolicy: &policy, ApprovalsReviewer: &reviewer}, nil
	}
	if mode, ok := ctx.Value(permissionContextKey{}).(PermissionMode); ok {
		if err := m.ValidatePermissionMode(mode); err != nil {
			return turnPermissions{}, err
		}
		policy, reviewer, sandbox, err := permissionPolicy(mode)
		return turnPermissions{&policy, &reviewer, sandbox}, err
	}
	if m.config.CommandApprovalEnabled {
		policy := m.sessionApprovalPolicy()
		return turnPermissions{ApprovalPolicy: &policy, SandboxPolicy: sessionTurnSandboxPolicy()}, nil
	}
	return turnPermissions{}, nil
}

func (m *Manager) threadPermissions(ctx context.Context) (policy, sandbox, reviewer *string, err error) {
	mode, selected := ctx.Value(permissionContextKey{}).(PermissionMode)
	if m.config.PersonalAccount {
		if selected {
			if e := m.ValidatePermissionMode(mode); e != nil {
				return nil, nil, nil, e
			}
		}
		return nil, nil, nil, nil
	}
	if !selected {
		if m.config.CommandApprovalEnabled || m.config.RuntimePermissionsEnabled {
			p, s := m.sessionApprovalPolicy(), SessionSandbox
			return &p, &s, nil, nil
		}
		return nil, nil, nil, nil
	}
	perms, err := m.turnPermissions(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	preset := "workspace-write"
	if mode == PermissionFull {
		preset = "danger-full-access"
	}
	return perms.ApprovalPolicy, &preset, perms.ApprovalsReviewer, nil
}

type publicationContextKey struct{}

type publicationMode uint8

const (
	publicationLegacy publicationMode = iota
	publicationStable
	publicationPreview
)

func negotiatedPublication(ctx context.Context) publicationMode {
	mode, _ := ctx.Value(publicationContextKey{}).(publicationMode)
	return mode
}

func WithPublicMessagePreview(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicationContextKey{}, publicationPreview)
}

func WithPublicMessagePublication(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicationContextKey{}, publicationStable)
}

func (m *Manager) SupportsPublicMessagePublication() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.config.RuntimePermissionsEnabled && m.config.ChatModelsEnabled && m.config.KimiK31Candidate && m.artifact.supportsNativeSkillMarketplace()
}

// Both capabilities currently require the exact canonical artifact containing 0030.
func (m *Manager) SupportsPublicMessagePreview() bool {
	return m.SupportsPublicMessagePublication()
}

func (m *Manager) publicationInstructions(ctx context.Context) string {
	instructions := m.sessionDeveloperInstructions()
	if mode := negotiatedPublication(ctx); mode != publicationLegacy && m.SupportsPublicMessagePublication() && !isScheduledDraft(ctx) {
		instructions += "\n[yijie-publication-v2]\n"
		if mode == publicationPreview {
			instructions += "[yijie-public-preview-v1]\n"
		}
		return instructions
	}
	return instructions
}

func (m *Manager) threadDeveloperInstructions(ctx context.Context) string {
	instructions := m.publicationInstructions(ctx) + m.imageToolInstructions(ctx) + m.documentInstructions()
	if (m.config.NativeSkillMarketplaceEnabled || m.config.LegacySkillCatalogEnabled) && !isScheduledDraft(ctx) {
		instructions += "\n\n" + explicitSkillUseInstructions
	}
	return instructions
}

// Called under threadOperation. A newly paired client can take over a loaded
// legacy thread at the next turn boundary without modifying previous turns.
func (m *Manager) pairPublicationTurn(ctx context.Context, threadID string) error {
	if previous, ok := m.publicationThreads[threadID]; ok && previous != negotiatedPublication(ctx) && m.SupportsPublicMessagePublication() && !isScheduledDraft(ctx) {
		// A resume of an already loaded native thread may ignore developer
		// instruction overrides. Reuse the checked idle unsubscribe/resume path.
		_, err := m.switchThreadLocked(ctx, threadID)
		return err
	}
	return nil
}

func (m *Manager) sessionDeveloperInstructions() string {
	if m.config.RuntimePermissionsEnabled {
		// KimiK31Candidate is validated against the immutable Runtime projection
		// before serving threads. Older/other Runtime profiles must never receive
		// a transport declaration they cannot consume.
		if m.config.ChatModelsEnabled && m.config.KimiK31Candidate {
			return permissionInstructions + "\n\n" + publicMessageTransportInstructions
		}
		return permissionInstructions
	}
	if m.config.DeterministicApprovalProducerEnabled {
		return feat137D4DeterministicManagedInstructions
	}
	if m.config.CommandApprovalEnabled {
		return feat137ManagedInstructions
	}
	return "Runtime Baseline 2 is read-only for workspace and operating-system actions. Do not modify files or request elevated permissions."
}

func sessionTurnSandboxPolicy() readOnlySandboxPolicy {
	return readOnlySandboxPolicy{Type: "readOnly", NetworkAccess: false}
}

func (m *Manager) SetNotificationHandler(handler NotificationHandler) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		return errors.New("notification handler must be set before Runtime startup")
	}
	m.notificationHandler = handler
	return nil
}

func (m *Manager) SetDynamicToolHandler(handler DynamicToolHandler) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		return errors.New("dynamic tool handler must be set before Runtime startup")
	}
	if m.config.DynamicToolsEnabled && handler == nil {
		return errors.New("dynamic tool handler is required when Runtime dynamic tools are enabled")
	}
	m.dynamicToolHandler = handler
	return nil
}

func (m *Manager) SetCommandApprovalHandler(handler CommandApprovalHandler) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		return errors.New("command approval handler must be set before Runtime startup")
	}
	if m.config.CommandApprovalEnabled && handler == nil {
		return errors.New("command approval handler is required when Runtime command approvals are enabled")
	}
	m.commandApprovalHandler = handler
	return nil
}

func (m *Manager) handleServerRequest(ctx context.Context, request serverRequest) serverRequestResult {
	if request.method == userInputMethod {
		return m.handleUserInput(ctx, request)
	}
	if request.method == hostimage.Method {
		return m.handleHostImage(ctx, request)
	}
	if request.method == "mcpServer/elicitation/request" {
		if result, handled := m.handleBuiltinWebElicitation(ctx, request); handled {
			return result
		}
		if result, handled := m.handleMarketElicitation(ctx, request); handled {
			return result
		}
		if result, handled := m.handleNativeMcpConfirmation(ctx, request); handled {
			return result
		}
		// Retired native providers cannot mint new approvals or reuse historical ones.
		return serverRequestResult{respond: true, value: map[string]any{"action": "decline", "content": nil, "_meta": nil}}
	}
	if m.config.RuntimePermissionsEnabled {
		if result, supported := m.handleRuntimePermissionRequest(ctx, request); supported {
			return result
		}
	}
	if request.method == RuntimeMethodCommandApproval && m.config.CommandApprovalEnabled {
		return m.handleCommandApprovalRequest(ctx, request)
	}
	if request.method != RuntimeMethodDynamicToolCall || !m.config.DynamicToolsEnabled {
		return serverRequestResult{respond: true, rpcError: &RPCError{
			Code: methodNotFoundCode, Message: "Method not supported by Yijie Agent Host Runtime Baseline 2",
		}}
	}
	var params struct {
		ThreadID  string          `json:"threadId"`
		TurnID    string          `json:"turnId"`
		CallID    string          `json:"callId"`
		Namespace *string         `json:"namespace"`
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(request.params)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&params); err != nil || params.ThreadID == "" || params.TurnID == "" ||
		params.CallID == "" || params.Tool != DynamicToolGenerateImage || params.Namespace != nil || len(params.Arguments) == 0 {
		return serverRequestResult{respond: true, rpcError: &RPCError{Code: -32602, Message: "Invalid dynamic tool call"}}
	}
	m.mu.Lock()
	handler := m.dynamicToolHandler
	m.mu.Unlock()
	if handler == nil {
		return serverRequestResult{respond: true, rpcError: &RPCError{Code: -32603, Message: "Dynamic tool unavailable"}}
	}
	result := handler(ctx, DynamicToolCall{
		ThreadID: params.ThreadID, TurnID: params.TurnID, CallID: params.CallID,
		Tool: params.Tool, Arguments: append(json.RawMessage(nil), params.Arguments...),
	})
	return serverRequestResult{respond: true, value: struct {
		ContentItems []map[string]string `json:"contentItems"`
		Success      bool                `json:"success"`
	}{ContentItems: []map[string]string{{"type": "inputText", "text": result.Text}}, Success: result.Success}}
}

func (m *Manager) handleCommandApprovalRequest(ctx context.Context, request serverRequest) serverRequestResult {
	cancel := serverRequestResult{respond: true, value: struct {
		Decision string `json:"decision"`
	}{Decision: "cancel"}}
	if !request.exactEnvelope {
		return cancel
	}
	m.mu.Lock()
	handler := m.commandApprovalHandler
	generation := m.runtimeGeneration
	m.mu.Unlock()
	if handler == nil || generation == "" {
		return cancel
	}
	params, err := decodeCommandApprovalParams(request.params)
	if err != nil {
		// The typed Runtime request identity becomes authoritative after the
		// exact outer envelope is accepted, before params eligibility. Notify the
		// Host authority so a malformed replay cannot receive a second response
		// or leave an existing same-key pending request actionable. The mapper
		// still forces Cancel for a newly rejected request and never trusts an
		// invalid payload to select a wider response.
		result := handler.HandleCommandApproval(ctx, CommandApprovalRequest{
			RuntimeGeneration: generation,
			RequestIDKey:      request.idKey,
		})
		if !result.Respond {
			return serverRequestResult{}
		}
		cancel.onResponseWritten = commandApprovalResponseWriteCallback(
			handler, generation, request.idKey, "",
		)
		return cancel
	}
	result := handler.HandleCommandApproval(ctx, CommandApprovalRequest{
		RuntimeGeneration:  generation,
		RequestIDKey:       request.idKey,
		ThreadID:           params.ThreadID,
		TurnID:             params.TurnID,
		ItemID:             params.ItemID,
		StartedAtMS:        params.StartedAtMS,
		SandboxPermissions: params.SandboxPermissions,
		Command:            params.Command,
		CommandActions:     params.CommandActions,
		Cwd:                params.Cwd,
		EnvironmentID:      params.EnvironmentID,
	})
	if !result.Respond {
		return serverRequestResult{}
	}
	if result.Decision != "accept" && result.Decision != "cancel" {
		return serverRequestResult{respond: true, rpcError: &RPCError{Code: -32603, Message: "Command approval unavailable"}}
	}
	return serverRequestResult{respond: true, value: struct {
		Decision string `json:"decision"`
	}{Decision: result.Decision}, onResponseWritten: commandApprovalResponseWriteCallback(
		handler, generation, request.idKey, params.ThreadID,
	)}
}

func commandApprovalResponseWriteCallback(
	handler CommandApprovalHandler,
	generation, requestIDKey, threadID string,
) func(error) {
	return func(err error) {
		handler.HandleCommandApprovalResponseWritten(CommandApprovalResponseWriteResult{
			RuntimeGeneration: generation,
			RequestIDKey:      requestIDKey,
			ThreadID:          threadID,
			Succeeded:         err == nil,
		})
	}
}

type commandApprovalParams struct {
	ThreadID           string
	TurnID             string
	ItemID             string
	StartedAtMS        int64
	SandboxPermissions string
	Command            string
	CommandActions     []CommandApprovalAction
	Cwd                string
	EnvironmentID      *string
}

func decodeCommandApprovalParams(raw json.RawMessage) (commandApprovalParams, error) {
	allowed := map[string]struct{}{
		"threadId": {}, "turnId": {}, "itemId": {}, "startedAtMs": {}, "command": {},
		"commandActions": {}, "cwd": {}, "approvalId": {}, "environmentId": {}, "reason": {},
		"availableDecisions": {}, "sandboxPermissions": {},
	}
	fields, err := decodeUniqueJSONObject(raw, allowed)
	if err != nil {
		return commandApprovalParams{}, err
	}
	for _, required := range []string{"threadId", "turnId", "itemId", "startedAtMs", "sandboxPermissions", "command", "commandActions", "cwd"} {
		if _, ok := fields[required]; !ok {
			return commandApprovalParams{}, errors.New("command approval request omitted a required field")
		}
	}
	var params commandApprovalParams
	if json.Unmarshal(fields["threadId"], &params.ThreadID) != nil || params.ThreadID == "" ||
		json.Unmarshal(fields["turnId"], &params.TurnID) != nil || params.TurnID == "" ||
		json.Unmarshal(fields["itemId"], &params.ItemID) != nil || params.ItemID == "" ||
		json.Unmarshal(fields["startedAtMs"], &params.StartedAtMS) != nil ||
		json.Unmarshal(fields["sandboxPermissions"], &params.SandboxPermissions) != nil ||
		!validCommandApprovalSandboxPermissions(params.SandboxPermissions) ||
		json.Unmarshal(fields["command"], &params.Command) != nil || params.Command == "" ||
		json.Unmarshal(fields["cwd"], &params.Cwd) != nil || params.Cwd == "" {
		return commandApprovalParams{}, errors.New("command approval request has an invalid required field")
	}
	if approvalID, ok := fields["approvalId"]; ok && string(approvalID) != "null" {
		return commandApprovalParams{}, errors.New("command approvalId must be absent or null")
	}
	if environmentID, ok := fields["environmentId"]; ok && string(environmentID) != "null" {
		var value string
		if json.Unmarshal(environmentID, &value) != nil || value == "" {
			return commandApprovalParams{}, errors.New("command environmentId is invalid")
		}
		params.EnvironmentID = &value
	}
	if reason, ok := fields["reason"]; ok && string(reason) != "null" {
		var value string
		if !utf8.Valid(reason) || json.Unmarshal(reason, &value) != nil || len(value) > maxApprovalReasonBytes ||
			!utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return commandApprovalParams{}, errors.New("command approval reason is invalid")
		}
		// Runtime reason is explanatory model text, not approval authority. It is
		// deliberately validated and discarded here so it cannot enter Host
		// session state, events, logs, replay fingerprints, or persistence.
	}
	var actions []json.RawMessage
	if json.Unmarshal(fields["commandActions"], &actions) != nil || len(actions) != 1 {
		return commandApprovalParams{}, errors.New("command approval requires one action")
	}
	actionFields, err := decodeUniqueJSONObject(actions[0], map[string]struct{}{"type": {}, "command": {}})
	if err != nil || len(actionFields) != 2 {
		return commandApprovalParams{}, errors.New("command approval action is invalid")
	}
	var action CommandApprovalAction
	if json.Unmarshal(actionFields["type"], &action.Type) != nil ||
		json.Unmarshal(actionFields["command"], &action.Command) != nil || action.Type == "" || action.Command == "" {
		return commandApprovalParams{}, errors.New("command approval action is invalid")
	}
	params.CommandActions = []CommandApprovalAction{action}
	return params, nil
}

func validCommandApprovalSandboxPermissions(value string) bool {
	switch value {
	case "use_default", "require_escalated", "with_additional_permissions":
		return true
	default:
		return false
	}
}

func (m *Manager) StartThread(ctx context.Context, cwd string) (ThreadInfo, error) {
	if err := m.checkPersonalProject(cwd); err != nil {
		return ThreadInfo{}, err
	}
	if isScheduledDraft(ctx) {
		return m.startDraftThread(ctx, cwd, "")
	}
	m.threadOperation.Lock()
	defer m.threadOperation.Unlock()
	if !m.config.MiniMax.Enabled && !m.config.FakeResponses.Enabled {
		return ThreadInfo{}, errors.New("model provider is not configured")
	}
	if err := validateWorkspace(cwd); err != nil {
		return ThreadInfo{}, err
	}
	selected, err := m.modelForContext(ctx)
	if err != nil {
		return ThreadInfo{}, err
	}
	params := struct {
		Model                 string            `json:"model"`
		ModelProvider         string            `json:"modelProvider"`
		Cwd                   string            `json:"cwd"`
		ApprovalPolicy        string            `json:"approvalPolicy"`
		ApprovalsReviewer     *string           `json:"approvalsReviewer,omitempty"`
		Sandbox               string            `json:"sandbox,omitempty"`
		Permissions           string            `json:"permissions,omitempty"`
		DeveloperInstructions string            `json:"developerInstructions"`
		BaseInstructions      *string           `json:"baseInstructions,omitempty"`
		Config                map[string]any    `json:"config,omitempty"`
		Ephemeral             bool              `json:"ephemeral"`
		DynamicTools          []dynamicToolSpec `json:"dynamicTools,omitempty"`
	}{
		Model:                 selected.Model,
		ModelProvider:         selected.Provider,
		Cwd:                   cwd,
		ApprovalPolicy:        m.sessionApprovalPolicy(),
		Sandbox:               SessionSandbox,
		DeveloperInstructions: m.threadDeveloperInstructions(ctx),
		Ephemeral:             false,
	}
	policy, sandbox, reviewer, err := m.threadPermissions(ctx)
	if err != nil {
		return ThreadInfo{}, err
	}
	if policy != nil {
		params.ApprovalPolicy, params.Sandbox, params.ApprovalsReviewer = *policy, *sandbox, reviewer
	}
	if m.config.RuntimePermissionsEnabled {
		instructions := currentExecutionBaseInstructions(ctx)
		params.BaseInstructions = &instructions
		params.Config = m.permissionVerificationConfig()
	}
	if m.config.DynamicToolsEnabled {
		if m.dynamicToolHandler == nil {
			return ThreadInfo{}, errors.New("dynamic tool handler is not configured")
		}
		params.DeveloperInstructions += " The Host-owned generate_image dynamic tool is explicitly allowed in this read-only session and does not modify the workspace. It is the only permitted tool. Call generate_image exactly once only when the user explicitly asks to generate a new image, or to generate from the current turn's single character reference image. Never call it for ordinary image viewing or analysis, and never invent image output."
		if marketPreparedFrom(ctx) != nil {
			params.DeveloperInstructions = strings.Replace(params.DeveloperInstructions, "It is the only permitted tool.", "It is the only permitted dynamic tool.", 1)
		}
		params.DynamicTools = []dynamicToolSpec{imageGenerationToolSpec()}
	}
	if m.config.ChatModelsEnabled {
		params.Config = applyModelConfig(params.Config, selected)
	}
	if prepared := marketPreparedFrom(ctx); prepared != nil {
		if params.Config == nil {
			params.Config = make(map[string]any)
		}
		for key, value := range prepared.Config {
			params.Config[key] = value
		}
	}
	params.BaseInstructions, err = m.expertBaseInstructions(ctx, params.BaseInstructions)
	if err != nil {
		return ThreadInfo{}, err
	}
	if !m.config.BuiltinWebEnabled {
		params.Config = expertThreadConfig(ctx, params.Config)
	}
	if m.config.HostImagesEnabled {
		if params.Config == nil {
			params.Config = make(map[string]any)
		}
		params.Config["yijie_host_images"] = ImageRoute(ctx) == "builtin" && !isScheduledDraft(ctx)
	}
	params.Config = m.artifactThreadConfig(params.Config)
	params.Config, err = m.mediaThreadConfig(ctx, params.Config, selected.Provider)
	if err != nil {
		return ThreadInfo{}, err
	}
	params.Config = m.executionProgressConfig(ctx, params.Config)
	params.Config, err = m.toolSearchThreadConfig(params.Config)
	if err != nil {
		return ThreadInfo{}, err
	}
	if m.config.RuntimePermissionsEnabled {
		params.DeveloperInstructions += retrievalCapabilityInstructions
	}
	params.Config, err = m.builtinWebThreadConfig(ctx, params.Config, selected.Provider)
	if err != nil {
		return ThreadInfo{}, err
	}
	var response threadResponse
	if m.config.PersonalAccount {
		params.Sandbox = ""
		params.Permissions = personalPermissionProfile
		approval, reviewer, selected := personalMode(ctx)
		params.ApprovalPolicy = approval
		params.ApprovalsReviewer = &reviewer
		params.Config = personalThreadPolicy(params.Config, selected)
	}
	if err := m.request(ctx, RuntimeMethodThreadStart, params, &response); err != nil {
		return ThreadInfo{}, err
	}
	if err := m.checkPersonalThreadFor(ctx, response); err != nil {
		return ThreadInfo{}, err
	}
	if ModelProfileID(ctx) != "" && (response.Model != selected.Model || response.ModelProvider != selected.Provider || response.ReasoningEffort != selected.Effort) {
		return ThreadInfo{}, errors.New("effective model profile mismatch")
	}
	thread, err := validateThreadResponse(response)
	if err != nil {
		return ThreadInfo{}, err
	}
	m.bindKimiK31Thread(ctx, thread)
	m.registerNativeToolsRoot(thread.ID)
	return thread, nil
}

func (m *Manager) ResumeThread(ctx context.Context, threadID string) (ThreadInfo, error) {
	if isScheduledDraft(ctx) {
		return m.resumeDraftThread(ctx, threadID)
	}
	m.threadOperation.Lock()
	defer m.threadOperation.Unlock()
	return m.resumeThread(ctx, threadID)
}

func (m *Manager) resumeThread(ctx context.Context, threadID string) (ThreadInfo, error) {
	if threadID == "" {
		return ThreadInfo{}, errors.New("Codex thread id is required")
	}
	type resumeParams struct {
		Model                 string         `json:"model,omitempty"`
		ModelProvider         string         `json:"modelProvider,omitempty"`
		ThreadID              string         `json:"threadId"`
		ApprovalPolicy        *string        `json:"approvalPolicy,omitempty"`
		ApprovalsReviewer     *string        `json:"approvalsReviewer,omitempty"`
		Sandbox               *string        `json:"sandbox,omitempty"`
		Permissions           string         `json:"permissions,omitempty"`
		DeveloperInstructions *string        `json:"developerInstructions,omitempty"`
		BaseInstructions      *string        `json:"baseInstructions,omitempty"`
		Config                map[string]any `json:"config,omitempty"`
	}
	params := resumeParams{ThreadID: threadID}
	if m.config.CommandApprovalEnabled || m.config.RuntimePermissionsEnabled || m.config.LegacySkillCatalogEnabled {
		developerInstructions := m.threadDeveloperInstructions(ctx)
		params.DeveloperInstructions = &developerInstructions
	}
	var err error
	params.ApprovalPolicy, params.Sandbox, params.ApprovalsReviewer, err = m.threadPermissions(ctx)
	if err != nil {
		return ThreadInfo{}, err
	}
	if m.config.RuntimePermissionsEnabled {
		baseInstructions := currentExecutionBaseInstructions(ctx)
		params.BaseInstructions = &baseInstructions
		params.Config = m.permissionVerificationConfig()
	}
	selected, err := m.modelForContext(ctx)
	if err != nil {
		return ThreadInfo{}, err
	}
	if ModelProfileID(ctx) != "" {
		params.Model = selected.Model
		params.ModelProvider = selected.Provider
		params.Config = applyModelConfig(params.Config, selected)
	}
	if prepared := marketPreparedFrom(ctx); prepared != nil {
		if params.Config == nil {
			params.Config = make(map[string]any)
		}
		for key, value := range prepared.Config {
			params.Config[key] = value
		}
	}
	params.BaseInstructions, err = m.expertBaseInstructions(ctx, params.BaseInstructions)
	if err != nil {
		return ThreadInfo{}, err
	}
	if !m.config.BuiltinWebEnabled {
		params.Config = expertThreadConfig(ctx, params.Config)
	}
	if m.config.HostImagesEnabled {
		if params.Config == nil {
			params.Config = make(map[string]any)
		}
		params.Config["yijie_host_images"] = ImageRoute(ctx) == "builtin" && !isScheduledDraft(ctx)
	}
	params.Config = m.artifactThreadConfig(params.Config)
	params.Config, err = m.mediaThreadConfig(ctx, params.Config, selected.Provider)
	if err != nil {
		return ThreadInfo{}, err
	}
	params.Config = m.executionProgressConfig(ctx, params.Config)
	params.Config, err = m.toolSearchThreadConfig(params.Config)
	if err != nil {
		return ThreadInfo{}, err
	}
	if m.config.RuntimePermissionsEnabled && params.DeveloperInstructions != nil {
		instructions := *params.DeveloperInstructions + retrievalCapabilityInstructions
		params.DeveloperInstructions = &instructions
	}
	params.Config, err = m.builtinWebThreadConfig(ctx, params.Config, selected.Provider)
	if err != nil {
		return ThreadInfo{}, err
	}
	m.forgetKimiK31Thread(threadID)
	var response threadResponse
	if m.config.PersonalAccount {
		approval, reviewer, selected := personalMode(ctx)
		params.ApprovalsReviewer = &reviewer
		params.Sandbox = nil
		params.Permissions = personalPermissionProfile
		params.ApprovalPolicy = &approval
		params.Config = personalThreadPolicy(params.Config, selected)
	}
	if err := m.request(ctx, RuntimeMethodThreadResume, params, &response); err != nil {
		return ThreadInfo{}, err
	}
	if err := m.checkPersonalThreadFor(ctx, response); err != nil {
		return ThreadInfo{}, err
	}
	if ModelProfileID(ctx) != "" && (response.Model != selected.Model || response.ModelProvider != selected.Provider || response.ReasoningEffort != selected.Effort) {
		return ThreadInfo{}, errors.New("effective model profile mismatch")
	}
	thread, err := validateThreadResponse(response)
	if err != nil {
		return ThreadInfo{}, err
	}
	if thread.ID != threadID {
		return ThreadInfo{}, errors.New("thread/resume returned an unexpected thread id")
	}
	m.bindKimiK31Thread(ctx, thread)
	m.registerNativeToolsRoot(thread.ID)
	return thread, nil
}

// ReadThread uses the stable, side-effect-free native history API. Raw Items
// remain process-local until the session adapter projects its closed safe fields.
func (m *Manager) ReadThread(ctx context.Context, threadID string) (json.RawMessage, error) {
	if threadID == "" {
		return nil, errors.New("Codex thread id is required")
	}
	var response struct {
		Thread json.RawMessage `json:"thread"`
	}
	if err := m.request(ctx, "thread/read", struct {
		ThreadID     string `json:"threadId"`
		IncludeTurns bool   `json:"includeTurns"`
	}{threadID, true}, &response); err != nil {
		return nil, err
	}
	var identity struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(response.Thread, &identity) != nil || identity.ID != threadID {
		return nil, errors.New("thread/read returned an unexpected thread id")
	}
	return response.Thread, nil
}

func (m *Manager) StartTurn(
	ctx context.Context,
	threadID string,
	input string,
	reasoningEffort string,
) (TurnInfo, error) {
	m.threadOperation.Lock()
	defer m.threadOperation.Unlock()
	if err := m.admitKimiK31Turn(ctx, threadID, reasoningEffort); err != nil {
		return TurnInfo{}, err
	}
	if err := m.pairPublicationTurn(ctx, threadID); err != nil {
		return TurnInfo{}, err
	}

	if threadID == "" {
		return TurnInfo{}, errors.New("Codex thread id is required")
	}
	if strings.TrimSpace(input) == "" {
		return TurnInfo{}, errors.New("turn input is required")
	}
	if len(input) > maxTurnInputBytes {
		return TurnInfo{}, fmt.Errorf("turn input exceeds %d bytes", maxTurnInputBytes)
	}
	if reasoningEffort == "" {
		reasoningEffort = "none"
	}
	if reasoningEffort != "none" && reasoningEffort != "high" {
		return TurnInfo{}, errors.New("reasoning effort must be none or high")
	}
	params := struct {
		ThreadID string `json:"threadId"`
		Input    []any  `json:"input"`
		Effort   string `json:"effort"`
		turnPermissions
	}{
		ThreadID: threadID,
		Input: []any{map[string]any{
			"type": "text",
			"text": input,
		}},
		Effort: reasoningEffort,
	}
	permissions, err := m.turnPermissions(ctx)
	if err != nil {
		return TurnInfo{}, err
	}
	params.turnPermissions = permissions
	var response turnStartResponse
	if err := m.request(ctx, RuntimeMethodTurnStart, params, &response); err != nil {
		return TurnInfo{}, err
	}
	if response.Turn.ID == "" {
		return TurnInfo{}, errors.New("turn/start response omitted turn id")
	}
	return TurnInfo{ID: response.Turn.ID, Status: response.Turn.Status}, nil
}

func (m *Manager) StartTurnV2(
	ctx context.Context,
	threadID string,
	inputs []UserInput,
	reasoningEffort string,
) (TurnInfo, error) {
	m.threadOperation.Lock()
	defer m.threadOperation.Unlock()
	if err := m.admitKimiK31Turn(ctx, threadID, reasoningEffort); err != nil {
		return TurnInfo{}, err
	}
	if err := m.pairPublicationTurn(ctx, threadID); err != nil {
		return TurnInfo{}, err
	}

	if id := ModelProfileID(ctx); id != "" && !m.ModelAvailable(id) {
		return TurnInfo{}, errors.New("selected model is unavailable")
	}

	if threadID == "" {
		return TurnInfo{}, errors.New("Codex thread id is required")
	}
	contentCount, skillCount := 0, 0
	for _, input := range inputs {
		if input.kind == "skill" {
			skillCount++
		} else {
			contentCount++
		}
	}
	if contentCount == 0 || contentCount > maxTurnV2InputCount || skillCount > 256 {
		return TurnInfo{}, fmt.Errorf("Runtime turn input count must be between 1 and %d", maxTurnV2InputCount)
	}
	if reasoningEffort == "" {
		reasoningEffort = "none"
	}
	if reasoningEffort != "none" && reasoningEffort != "high" && !(reasoningEffort == "max" && m.config.ChatModelsEnabled && (ModelProfileID(ctx) == "kimi-k3-max-v1" || ModelProfileID(ctx) == KimiK31ProfileID)) {
		return TurnInfo{}, errors.New("reasoning effort must be none or high")
	}
	wireInputs := make([]any, 0, len(inputs))
	for _, input := range inputs {
		wire, err := input.wireValue()
		if err != nil {
			return TurnInfo{}, err
		}
		wireInputs = append(wireInputs, wire)
	}
	if isScheduledDraft(ctx) {
		return m.startDraftTurnLocked(ctx, threadID, wireInputs)
	}
	params := struct {
		ClientUserMessageID string `json:"clientUserMessageId,omitempty"`
		ThreadID            string `json:"threadId"`
		Input               []any  `json:"input"`
		Effort              string `json:"effort"`
		turnPermissions
	}{
		ThreadID: threadID, Input: wireInputs, Effort: reasoningEffort, ClientUserMessageID: clientUserMessageID(ctx),
	}
	permissions, err := m.turnPermissions(ctx)
	if err != nil {
		return TurnInfo{}, err
	}
	params.turnPermissions = permissions
	if err := m.recordTurnMentions(ctx, threadID); err != nil {
		return TurnInfo{}, err
	}
	var response turnStartResponse
	if err := m.request(ctx, RuntimeMethodTurnStart, params, &response); err != nil {
		return TurnInfo{}, err
	}
	if response.Turn.ID == "" {
		return TurnInfo{}, errors.New("turn/start response omitted turn id")
	}
	if marketPreparedFrom(ctx) != nil {
		if err := m.BindMarketTurn(ctx, threadID, response.Turn.ID); err != nil {
			return TurnInfo{}, err
		}
	}
	return TurnInfo{ID: response.Turn.ID, Status: response.Turn.Status}, nil
}

func (m *Manager) InterruptTurn(ctx context.Context, threadID, turnID string) error {
	if threadID == "" || turnID == "" {
		return errors.New("Codex thread id and turn id are required")
	}
	m.builtinWebTurn(BuiltinWebTurnEvent{threadID, turnID, "stopped"})
	var marketErr error
	m.market.mu.Lock()
	if state := m.market.turns[threadID]; state != nil && state.turn == turnID {
		marketErr = m.revokeMarketStateLocked(ctx, state, broker.RevokeReasonUserCancelled)
	}
	m.market.mu.Unlock()
	err := m.request(ctx, RuntimeMethodTurnInterrupt, struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}{ThreadID: threadID, TurnID: turnID}, &struct{}{})
	if marketErr == nil {
		return err
	}
	return errors.Join(marketErr, err)
}

func (m *Manager) DeleteThread(ctx context.Context, threadID string) error {
	if threadID == "" {
		return errors.New("Codex thread id is required")
	}
	m.mu.Lock()
	if _, exists := m.deleteWaiters[threadID]; exists {
		m.mu.Unlock()
		return errors.New("thread/delete is already pending")
	}
	waiter := make(chan struct{})
	m.deleteWaiters[threadID] = waiter
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if current := m.deleteWaiters[threadID]; current == waiter {
			delete(m.deleteWaiters, threadID)
		}
		m.mu.Unlock()
	}()
	if err := m.request(ctx, RuntimeMethodThreadDelete, struct {
		ThreadID string `json:"threadId"`
	}{ThreadID: threadID}, &struct{}{}); err != nil {
		return err
	}
	timer := time.NewTimer(m.config.RequestTimeout)
	defer timer.Stop()
	select {
	case <-waiter:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("thread/delete notification was not confirmed")
	}
}

func IsThreadNotFound(err error, threadID string) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.Code == -32600 && rpcError.Message == "thread not found: "+threadID
}

func (m *Manager) request(ctx context.Context, method string, params, result any) error {
	if method == RuntimeMethodTurnStart && m.config.NativeSkillMarketplaceEnabled && !m.skillSubmissionReady.Load() && ctx.Value(skillAdmissionContextKey{}) != m {
		return errors.New("Skill maintenance is pending")
	}
	if method == RuntimeMethodTurnStart && m.config.NativeSkillMarketplaceEnabled && ctx.Value(skillAdmissionContextKey{}) != m {
		m.skillResourceAdmission.RLock()
		defer m.skillResourceAdmission.RUnlock()
	}
	m.mu.Lock()
	client := m.client
	ready := m.status.Ready && m.status.State == StateReady
	m.mu.Unlock()
	if !ready || client == nil {
		return errors.New("Codex Runtime is not ready")
	}
	requestCtx, cancel := context.WithTimeout(ctx, m.config.RequestTimeout)
	defer cancel()
	if err := client.Request(requestCtx, method, params, result); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

func validateWorkspace(cwd string) error {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return errors.New("workspace cwd must be an absolute path")
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return fmt.Errorf("stat workspace cwd: %w", err)
	}
	if !info.IsDir() {
		return errors.New("workspace cwd is not a directory")
	}
	return nil
}

func validateThreadResponse(response threadResponse) (ThreadInfo, error) {
	if response.Thread.ID == "" || response.Thread.SessionID == "" || response.Model == "" || response.ModelProvider == "" {
		return ThreadInfo{}, errors.New("thread response is incomplete")
	}
	turns := make([]TurnInfo, 0, len(response.Thread.Turns))
	for _, turn := range response.Thread.Turns {
		if turn.ID == "" {
			continue
		}
		turns = append(turns, TurnInfo{ID: turn.ID, Status: turn.Status})
	}
	return ThreadInfo{
		ID:              response.Thread.ID,
		RuntimeSession:  response.Thread.SessionID,
		Model:           response.Model,
		ReasoningEffort: response.ReasoningEffort,
		ModelProvider:   response.ModelProvider,
		Turns:           turns,
	}, nil
}
