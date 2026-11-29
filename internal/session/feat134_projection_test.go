package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestFEAT134V4ProjectsAgentPhaseAndStablePlanSnapshots(t *testing.T) {
	store := openBoundFEAT134Store(t)
	v4 := NewEventHubVersion(EventSchemaVersionV4, 32, 8)
	service := NewService(&fakeRuntime{}, store, NewEventHub(32, 8), nil, WithV4Events(v4))

	service.HandleNotification(RuntimeNotificationItemStarted, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID,
		"item": map[string]any{"id": "agent-1", "type": "agentMessage", "text": "starting", "phase": "commentary"},
	}))
	service.HandleNotification(RuntimeNotificationItemAgentMessageDelta, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID, "itemId": "agent-1", "delta": "working",
	}))
	service.HandleNotification(RuntimeNotificationTurnPlanUpdated, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID, "explanation": "safe plan",
		"plan": []any{
			map[string]any{"step": "done", "status": "completed"},
			map[string]any{"step": "active", "status": "inProgress"},
			map[string]any{"step": "next", "status": "pending"},
		},
	}))
	service.HandleNotification(RuntimeNotificationItemCompleted, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID,
		"item": map[string]any{"id": "agent-1", "type": "agentMessage", "text": "final", "phase": "final_answer"},
	}))
	service.HandleNotification(RuntimeNotificationItemStarted, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID,
		"item": map[string]any{"id": "agent-2", "type": "agentMessage", "text": "", "phase": nil},
	}))
	service.HandleNotification(RuntimeNotificationTurnPlanUpdated, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID, "plan": []any{},
	}))

	_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	wantTypes := []string{
		EventItemStarted, EventItemAgentMessageDelta, EventTurnPlanUpdated,
		EventItemCompleted, EventItemStarted, EventTurnPlanUpdated,
	}
	if len(replay) != len(wantTypes) {
		t.Fatalf("unexpected v4 replay: %+v", replay)
	}
	contract := compileAgentSessionEventV4Contract(t)
	for index, event := range replay {
		if event.EventType != wantTypes[index] || event.SchemaVersion != EventSchemaVersionV4 {
			t.Fatalf("unexpected event %d: %+v", index, event)
		}
		validateFEAT134Event(t, contract, event)
	}
	if phase := *replay[0].Payload.Phase; phase == nil || *phase != "commentary" || replay[0].Payload.Text == nil || *replay[0].Payload.Text != "starting" {
		t.Fatalf("started phase was not authoritative: %+v", replay[0].Payload)
	}
	if replay[1].Payload.Phase != nil || replay[1].Payload.Delta == nil || *replay[1].Payload.Delta != "working" {
		t.Fatalf("delta leaked lifecycle metadata: %+v", replay[1].Payload)
	}
	if phase := *replay[3].Payload.Phase; phase == nil || *phase != "final_answer" || replay[3].Payload.Text == nil || *replay[3].Payload.Text != "final" {
		t.Fatalf("completed phase did not refine the item: %+v", replay[3].Payload)
	}
	if replay[4].Payload.Phase == nil || *replay[4].Payload.Phase != nil {
		t.Fatalf("unclassified Runtime phase was not explicit null: %+v", replay[4].Payload)
	}
	plan := *replay[2].Payload.Plan
	if len(plan) != 3 || plan[1].Status != "in_progress" || replay[2].Payload.Explanation == nil || **replay[2].Payload.Explanation != "safe plan" {
		t.Fatalf("stable plan snapshot was not normalized: %+v", replay[2].Payload)
	}
	if len(*replay[5].Payload.Plan) != 0 || replay[5].Payload.Explanation == nil || *replay[5].Payload.Explanation != nil {
		t.Fatalf("empty plan did not explicitly clear prior state: %+v", replay[5].Payload)
	}
	_, legacy, _, cancelLegacy, err := service.SubscribeEvents(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancelLegacy()
	if len(legacy) < 1 || legacy[0].EventType != EventItemStarted || legacy[0].Payload.Text != nil || legacy[0].Payload.Phase != nil {
		t.Fatalf("v4 lifecycle authority changed the v1 projection: %+v", legacy)
	}
}

func TestFEAT134V4KeepsStructuredNonReasoningContentOpaque(t *testing.T) {
	store := openBoundFEAT134Store(t)
	v4 := NewEventHubVersion(EventSchemaVersionV4, 8, 2)
	var logs bytes.Buffer
	service := NewService(
		&fakeRuntime{}, store, NewEventHub(8, 2), slog.New(slog.NewTextHandler(&logs, nil)),
		WithV4Events(v4), WithRawReasoningProjection(true),
	)
	const contentCanary = "FEAT134_STRUCTURED_USER_CONTENT_CANARY"
	notification := map[string]any{
		"threadId": testThreadID,
		"turnId":   testTurnID,
		"item": map[string]any{
			"id":   "user-1",
			"type": "userMessage",
			"content": []any{
				map[string]any{"type": "text", "text": contentCanary},
			},
		},
	}
	service.HandleNotification(RuntimeNotificationItemStarted, rawJSON(t, notification))
	service.HandleNotification(RuntimeNotificationItemCompleted, rawJSON(t, notification))

	_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if len(replay) != 2 || replay[0].EventType != EventItemStarted || replay[1].EventType != EventItemCompleted {
		t.Fatalf("structured non-reasoning content broke the lifecycle: %+v", replay)
	}
	for _, event := range replay {
		if event.Payload.ItemType != "userMessage" || event.Payload.Text != nil || event.Payload.Phase != nil {
			t.Fatalf("structured user content crossed the v4 projection: %+v", event.Payload)
		}
	}
	if strings.Contains(logs.String(), contentCanary) {
		t.Fatal("structured non-reasoning content entered Host logs")
	}
}

func requireProjectionWarning(t *testing.T, events []Event, code, message string) {
	t.Helper()
	if len(events) != 1 {
		t.Fatalf("expected a single projection warning, got %+v", events)
	}
	e := events[0]
	if e.EventType != EventWarning || e.Terminal || e.TurnID != "" || e.ItemID != "" ||
		e.Payload.Code != code || e.Payload.Message == nil || *e.Payload.Message != message ||
		e.Payload.WillRetry == nil || *e.Payload.WillRetry || validateV4Event(e) != nil {
		t.Fatalf("invalid projection warning: %+v", e)
	}
}

func TestFEAT134RejectsMalformedPlanSourcesWithoutInventingClearState(t *testing.T) {
	tests := []struct {
		name string
		plan any
		omit bool
	}{
		{name: "missing plan", omit: true},
		{name: "null plan", plan: nil},
		{name: "missing step text", plan: []any{map[string]any{"status": "pending"}}},
		{name: "runtime output spelling", plan: []any{map[string]any{"step": "source drift", "status": "in_progress"}}},
		{name: "unknown status", plan: []any{map[string]any{"step": "source drift", "status": "unknown"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := openBoundFEAT134Store(t)
			v4 := NewEventHubVersion(EventSchemaVersionV4, 8, 2)
			var logs bytes.Buffer
			service := NewService(
				&fakeRuntime{}, store, NewEventHub(8, 2), slog.New(slog.NewTextHandler(&logs, nil)), WithV4Events(v4),
			)
			notification := map[string]any{
				"threadId":    testThreadID,
				"turnId":      testTurnID,
				"explanation": "FEAT134_PLAN_SOURCE_CANARY",
			}
			if !test.omit {
				notification["plan"] = test.plan
			}
			service.HandleNotification(RuntimeNotificationTurnPlanUpdated, rawJSON(t, notification))

			_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			requireProjectionWarning(t, replay, v4ProjectionLimitCode, v4ProjectionLimitMessage)
			if strings.Contains(logs.String(), "FEAT134_PLAN_SOURCE_CANARY") {
				t.Fatal("malformed plan body entered Host logs")
			}
		})
	}
}

func TestFEAT134RejectsMissingAuthoritativeRuntimeFields(t *testing.T) {
	tests := []struct {
		name           string
		method         string
		params         map[string]any
		nativeTerminal bool
	}{
		{
			name: "agent item text missing", method: RuntimeNotificationItemStarted,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID,
				"item": map[string]any{"id": "agent-1", "type": "agentMessage", "phase": "commentary"}},
		},
		{
			name: "agent item text null", method: RuntimeNotificationItemCompleted,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID,
				"item": map[string]any{"id": "agent-1", "type": "agentMessage", "text": nil, "phase": "final_answer"}},
		},
		{
			name: "agent delta missing", method: RuntimeNotificationItemAgentMessageDelta,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID, "itemId": "agent-1"},
		},
		{
			name: "reasoning delta missing", method: RuntimeNotificationReasoningTextDelta,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID, "itemId": "reasoning-1", "contentIndex": 0},
		},
		{
			name: "reasoning content index missing", method: RuntimeNotificationReasoningTextDelta,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID, "itemId": "reasoning-1", "delta": "synthetic"},
		},
		{
			name: "reasoning completed content has non-string entry", method: RuntimeNotificationItemCompleted,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID,
				"item": map[string]any{"id": "reasoning-1", "type": "reasoning", "content": []any{map[string]any{"text": "synthetic"}}}},
		},
		{
			name: "turn started source spelling drift", method: RuntimeNotificationTurnStarted,
			params: map[string]any{"threadId": testThreadID, "turn": map[string]any{"id": testTurnID, "status": "in_progress"}},
		},
		{
			name: "error message missing", method: RuntimeNotificationError,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID, "error": map[string]any{}, "willRetry": false},
		},
		{
			name: "error retry flag missing", method: RuntimeNotificationError,
			params: map[string]any{"threadId": testThreadID, "turnId": testTurnID,
				"error": map[string]any{"message": "FEAT134_ERROR_SOURCE_CANARY"}},
		},
		{
			name: "terminal error message missing", method: RuntimeNotificationTurnCompleted,
			params: map[string]any{"threadId": testThreadID,
				"turn": map[string]any{"id": testTurnID, "status": "failed", "error": map[string]any{}}},
			nativeTerminal: true,
		},
		{
			name:   "warning message missing",
			method: RuntimeNotificationWarning,
			params: map[string]any{"threadId": testThreadID},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := openBoundFEAT134Store(t)
			v4 := NewEventHubVersion(EventSchemaVersionV4, 8, 2)
			service := NewService(
				&fakeRuntime{}, store, NewEventHub(8, 2), nil, WithV4Events(v4), WithRawReasoningProjection(true),
			)
			service.HandleNotification(test.method, rawJSON(t, test.params))
			_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancel()

			_, legacy, _, cancelLegacy, err := service.SubscribeEvents(testSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancelLegacy()
			if test.nativeTerminal {
				// The native failed status is authoritative even without error detail.
				for _, events := range [][]Event{replay, legacy} {
					if len(events) != 1 || events[0].EventType != EventTurnCompleted || !events[0].Terminal ||
						events[0].TurnID != testTurnID || events[0].Payload.Status != "failed" || events[0].Payload.Code != "" ||
						events[0].Payload.Message != nil {
						t.Fatalf("failed native turn with empty detail: %+v", events)
					}
				}
			} else {
				requireProjectionWarning(t, replay, v4ProjectionLimitCode, v4ProjectionLimitMessage)
				if len(legacy) != 0 {
					t.Fatalf("v4 structural failure leaked into v1: %+v", legacy)
				}
			}
		})
	}
}

func TestFEAT134CanonicalV4FixturesPassClosedProducerValidation(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate FEAT-134 fixture test source")
	}
	fixtureRoot := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "..", "..", "api", "fixtures", "agent", "session-event-v4"))
	files := []string{
		"agent-message-commentary-started.json",
		"agent-message-final-completed.json",
		"agent-message-null-phase-started.json",
		"turn-plan-cleared.json",
		"turn-plan-updated.json",
	}
	contract := compileAgentSessionEventV4Contract(t)
	for _, name := range files {
		t.Run(name, func(t *testing.T) {
			encoded, err := os.ReadFile(filepath.Join(fixtureRoot, name))
			if err != nil {
				t.Fatal(err)
			}
			var event Event
			if err := json.Unmarshal(encoded, &event); err != nil {
				t.Fatal(err)
			}
			if err := validateV4RetainedEvent(event); err != nil {
				t.Fatalf("canonical fixture failed closed producer validation: %v", err)
			}
			validateFEAT134Event(t, contract, event)
		})
	}
}

func TestFEAT134V4ClosedProducerRejectsNullCollections(t *testing.T) {
	var nilPlan []PlanStep
	var nilContents []ReasoningContent
	tests := []struct {
		name  string
		event Event
	}{
		{
			name: "plan null",
			event: Event{TaskID: testTaskID, AgentSessionID: testSessionID, CodexThreadID: testThreadID,
				TurnID: testTurnID, EventType: EventTurnPlanUpdated, Payload: EventPayload{Plan: &nilPlan}},
		},
		{
			name: "reasoning contents null",
			event: Event{TaskID: testTaskID, AgentSessionID: testSessionID, CodexThreadID: testThreadID,
				TurnID: testTurnID, ItemID: "reasoning-1", EventType: EventItemReasoningFinalized,
				Payload: EventPayload{Status: "unavailable", ReasonCode: "reasoning_not_emitted", Contents: &nilContents}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hub := NewEventHubVersion(EventSchemaVersionV4, 8, 2)
			if _, err := hub.Publish(test.event); !errors.Is(err, ErrEventLimitExceeded) {
				t.Fatalf("expected closed producer rejection, got %v", err)
			}
		})
	}
}

func TestFEAT134RawReasoningDoesNotFollowV3ArtifactNegotiation(t *testing.T) {
	store := openBoundFEAT134Store(t)
	v3 := NewEventHubVersion(EventSchemaVersionV3, 16, 8)
	service := NewService(&fakeRuntime{}, store, NewEventHub(16, 8), nil, WithV3Artifacts(v3, nil, false))
	service.HandleNotification(RuntimeNotificationReasoningTextDelta, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID, "itemId": "reasoning-private",
		"contentIndex": 0, "delta": "must not project",
	}))
	service.HandleNotification(RuntimeNotificationItemCompleted, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID,
		"item": map[string]any{"id": "reasoning-private", "type": "reasoning", "content": []string{"must not project"}},
	}))
	_, replay, _, cancel, err := service.SubscribeEventsV3(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if len(replay) != 1 || replay[0].EventType != EventItemCompleted {
		t.Fatalf("v3 artifact negotiation authorized raw reasoning: %+v", replay)
	}
}

func TestFEAT134V4RawReasoningRequiresExplicitAuthorityAndStaysMemoryOnly(t *testing.T) {
	home := filepath.Join(t.TempDir(), "host-home")
	store, err := OpenStore(home)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Reserve(Record{TaskID: testTaskID, AgentSessionID: testSessionID, Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindThread(testSessionID, testThreadID, "runtime-session", codex.MiniMaxModel, codex.MiniMaxProviderID); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	v4 := NewEventHubVersion(EventSchemaVersionV4, 16, 8)
	service := NewService(
		&fakeRuntime{}, store, NewEventHub(16, 8), slog.New(slog.NewTextHandler(&logs, nil)),
		WithV4Events(v4), WithRawReasoningProjection(true),
	)
	const rawCanary = "FEAT134_RAW_REASONING_CANARY"
	service.HandleNotification(RuntimeNotificationReasoningTextDelta, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID, "itemId": "reasoning-1",
		"contentIndex": 0, "delta": rawCanary,
	}))
	service.HandleNotification(RuntimeNotificationItemCompleted, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID,
		"item": map[string]any{"id": "reasoning-1", "type": "reasoning", "content": []string{rawCanary}},
	}))

	_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if len(replay) != 3 || replay[0].EventType != EventItemReasoningTextDelta ||
		replay[1].EventType != EventItemReasoningFinalized || replay[2].EventType != EventItemCompleted {
		t.Fatalf("unexpected v4 raw-reasoning lifecycle: %+v", replay)
	}
	contract := compileAgentSessionEventV4Contract(t)
	for _, event := range replay {
		validateFEAT134Event(t, contract, event)
	}
	if err := store.db.Sync(); err != nil {
		t.Fatal(err)
	}
	database, err := os.ReadFile(filepath.Join(home, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), rawCanary) || bytes.Contains(database, []byte(rawCanary)) {
		t.Fatal("raw reasoning entered Host logs or bbolt")
	}
}

func TestFEAT134V4ProjectionWarningPreservesNativeTerminal(t *testing.T) {
	home := filepath.Join(t.TempDir(), "host-home")
	store, err := OpenStore(home)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Reserve(Record{TaskID: testTaskID, AgentSessionID: testSessionID, Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindThread(testSessionID, testThreadID, "runtime-session", codex.MiniMaxModel, codex.MiniMaxProviderID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindTurn(testSessionID, testTurnID); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	v4 := NewEventHubVersion(EventSchemaVersionV4, 16, 8)
	service := NewService(&fakeRuntime{}, store, NewEventHub(16, 8), slog.New(slog.NewTextHandler(&logs, nil)), WithV4Events(v4))
	const canary = "FEAT134_BODY_CANARY"
	oversize := canary + strings.Repeat("x", maxV4AgentTextBytes)
	service.HandleNotification(RuntimeNotificationItemCompleted, rawJSON(t, map[string]any{
		"threadId": testThreadID, "turnId": testTurnID,
		"item": map[string]any{"id": "agent-oversize", "type": "agentMessage", "text": oversize, "phase": "final_answer"},
	}))
	service.HandleNotification(RuntimeNotificationTurnCompleted, rawJSON(t, map[string]any{
		"threadId": testThreadID,
		"turn":     map[string]any{"id": testTurnID, "status": "completed", "error": nil},
	}))

	_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if len(replay) != 2 || replay[0].EventType != EventWarning || replay[0].Terminal ||
		replay[1].EventType != EventTurnCompleted || !replay[1].Terminal {
		t.Fatalf("unexpected sanitized failure sequence: %+v", replay)
	}
	for _, event := range replay {
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte(canary)) {
			t.Fatalf("projection failure leaked or drifted: %s", encoded)
		}
	}
	if replay[1].Payload.Status != "completed" || replay[1].Payload.Code != "" {
		t.Fatalf("projection warning changed the Runtime status: %+v", replay[1])
	}
	if replay[0].Payload.Code != v4ProjectionLimitCode || replay[0].Payload.Message == nil || *replay[0].Payload.Message != v4ProjectionLimitMessage {
		t.Fatal("projection warning lost its safe diagnostic")
	}
	_, nativeEvents, _, cancelNative, err := service.SubscribeNativeEvents(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancelNative()
	if len(nativeEvents) != 2 || nativeEvents[0].Terminal || !nativeEvents[1].Terminal || nativeEvents[1].Payload.Native.Turn == nil || *nativeEvents[1].Payload.Native.Turn.Status != "completed" {
		t.Fatal("display limit changed native execution facts")
	}
	if err := store.db.Sync(); err != nil {
		t.Fatal(err)
	}
	database, err := os.ReadFile(filepath.Join(home, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), canary) || bytes.Contains(database, []byte(canary)) {
		t.Fatal("rejected body entered Host logs or bbolt")
	}
}

func TestFEAT134V4HubRejectsOversizeBeforeRetentionWithoutSequenceGap(t *testing.T) {
	hub := NewEventHubVersion(EventSchemaVersionV4, 8, 2)
	message := strings.Repeat("x", maxV4EventDataBytes)
	willRetry := false
	if _, err := hub.Publish(Event{
		TaskID: testTaskID, AgentSessionID: testSessionID, CodexThreadID: testThreadID,
		EventType: EventWarning,
		Payload:   EventPayload{Message: &message, WillRetry: &willRetry},
	}); !errors.Is(err, ErrEventLimitExceeded) {
		t.Fatalf("expected aggregate limit rejection, got %v", err)
	}
	safe := "safe"
	published, err := hub.Publish(Event{
		TaskID: testTaskID, AgentSessionID: testSessionID, CodexThreadID: testThreadID,
		EventType: EventWarning,
		Payload:   EventPayload{Message: &safe, WillRetry: &willRetry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if published.Sequence != 1 {
		t.Fatalf("rejected event consumed sequence: %+v", published)
	}
}

func TestFEAT134FixedReasoningEffortOverridesTurnRequest(t *testing.T) {
	store := openBoundFEAT134Store(t)
	gotEffort := ""
	runtime := &fakeRuntime{startTurn: func(_, _, effort string) (codex.TurnInfo, error) {
		gotEffort = effort
		return codex.TurnInfo{ID: testTurnID, Status: "inProgress"}, nil
	}}
	service := NewService(runtime, store, NewEventHub(8, 2), nil, WithFixedReasoningEffort("high"))
	if _, err := service.StartTurn(context.Background(), StartTurnInput{
		AgentSessionID: testSessionID, Input: "safe text", ReasoningEffort: "none",
	}); err != nil {
		t.Fatal(err)
	}
	if gotEffort != "high" {
		t.Fatalf("managed effective effort drifted: %q", gotEffort)
	}
}

func TestFEAT134FixedReasoningEffortOverridesMultimodalTurnRequest(t *testing.T) {
	store := openBoundFEAT134Store(t)
	gotEffort := ""
	runtime := &multimodalTestRuntime{startV2: func(_ string, _ []codex.UserInput, effort string) (codex.TurnInfo, error) {
		gotEffort = effort
		return codex.TurnInfo{ID: testTurnID, Status: "inProgress"}, nil
	}}
	service := NewService(runtime, store, NewEventHub(8, 2), nil, WithFixedReasoningEffort("high"))
	if _, err := service.StartTurnV2(context.Background(), StartTurnV2Input{
		AgentSessionID:  testSessionID,
		OperationID:     testTurnOperationID,
		ContentBlocks:   []TurnContentBlock{{Type: ContentBlockText, Text: "safe text"}},
		ReasoningEffort: "none",
	}); err != nil {
		t.Fatal(err)
	}
	if gotEffort != "high" {
		t.Fatalf("managed multimodal effective effort drifted: %q", gotEffort)
	}
}

func TestFEAT134OversizeTraceDoesNotRejectSharedOperationsAndFailsOnlyV4Projection(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "host-home"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	oversizeTrace := TraceContext{TraceID: strings.Repeat("t", maxV4IdentityRunes+1)}
	runtime := &fakeRuntime{
		startThread: func(string) (codex.ThreadInfo, error) {
			return codex.ThreadInfo{
				ID: testThreadID, RuntimeSession: "runtime-session",
				Model: codex.MiniMaxModel, ModelProvider: codex.MiniMaxProviderID,
			}, nil
		},
		resume: func(string) (codex.ThreadInfo, error) {
			return codex.ThreadInfo{
				ID: testThreadID, RuntimeSession: "runtime-session",
				Model: codex.MiniMaxModel, ModelProvider: codex.MiniMaxProviderID,
			}, nil
		},
		startTurn: func(_, _, _ string) (codex.TurnInfo, error) {
			return codex.TurnInfo{ID: testTurnID, Status: "inProgress"}, nil
		},
	}
	v4 := NewEventHubVersion(EventSchemaVersionV4, 16, 8)
	service := NewService(runtime, store, NewEventHub(16, 8), nil, WithV4Events(v4))
	record, err := service.StartSession(context.Background(), StartSessionInput{
		TaskID: testTaskID, Cwd: t.TempDir(), Trace: oversizeTrace,
	})
	if err != nil {
		t.Fatalf("shared StartSession rejected v4-only trace bound: %v", err)
	}
	if _, err := service.ResumeSession(context.Background(), record.AgentSessionID, oversizeTrace); err != nil {
		t.Fatalf("shared ResumeSession rejected v4-only trace bound: %v", err)
	}
	if _, err := service.StartTurn(context.Background(), StartTurnInput{
		AgentSessionID: record.AgentSessionID, Input: "synthetic", ReasoningEffort: "none", Trace: oversizeTrace,
	}); err != nil {
		t.Fatalf("shared StartTurn rejected v4-only trace bound: %v", err)
	}
	service.HandleNotification(RuntimeNotificationTurnStarted, rawJSON(t, map[string]any{
		"threadId": testThreadID,
		"turn":     map[string]any{"id": testTurnID, "status": "inProgress"},
	}))
	if err := service.InterruptTurn(context.Background(), record.AgentSessionID, testTurnID, oversizeTrace); err != nil {
		t.Fatalf("shared InterruptTurn rejected v4-only trace bound: %v", err)
	}

	_, legacy, _, cancelLegacy, err := service.SubscribeEvents(record.AgentSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancelLegacy()
	if len(legacy) != 1 || legacy[0].EventType != EventTurnStarted || legacy[0].TraceID != oversizeTrace.TraceID {
		t.Fatalf("shared legacy projection changed: %+v", legacy)
	}
	_, replay, _, cancel, err := service.SubscribeEventsV4(record.AgentSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	requireProjectionWarning(t, replay, v4ProjectionLimitCode, v4ProjectionLimitMessage)
	if replay[0].TraceID != "" {
		t.Fatalf("oversize trace did not fail content-free at the v4 publish boundary: %+v", replay)
	}

	v2Store := openBoundFEAT134Store(t)
	v2Runtime := &multimodalTestRuntime{startV2: func(_ string, _ []codex.UserInput, _ string) (codex.TurnInfo, error) {
		return codex.TurnInfo{ID: testTurnID, Status: "inProgress"}, nil
	}}
	v2Service := NewService(v2Runtime, v2Store, NewEventHub(8, 2), nil, WithV4Events(NewEventHubVersion(EventSchemaVersionV4, 8, 2)))
	if _, err := v2Service.StartTurnV2(context.Background(), StartTurnV2Input{
		AgentSessionID: testSessionID, OperationID: testTurnOperationID,
		ContentBlocks: []TurnContentBlock{{Type: ContentBlockText, Text: "synthetic"}},
		Trace:         oversizeTrace,
	}); err != nil {
		t.Fatalf("shared StartTurnV2 rejected v4-only trace bound: %v", err)
	}
}

func TestFEAT134AgentDeltaPreservesNativeIdentityWithoutLifecycleInference(t *testing.T) {
	otherTurnID := "019c0123-4567-7abc-8123-456789abcdf0"
	tests := []struct {
		name          string
		lifecycleType string
		lifecycleTurn string
		lifecycleItem string
		deltaTurn     string
		deltaItem     string
	}{
		{name: "another item", lifecycleType: "agentMessage", lifecycleTurn: testTurnID, lifecycleItem: "agent-1", deltaTurn: testTurnID, deltaItem: "agent-2"},
		{name: "another turn", lifecycleType: "agentMessage", lifecycleTurn: testTurnID, lifecycleItem: "agent-1", deltaTurn: otherTurnID, deltaItem: "agent-1"},
		{name: "independent reasoning item", lifecycleType: "reasoning", lifecycleTurn: testTurnID, lifecycleItem: "reasoning-1", deltaTurn: testTurnID, deltaItem: "agent-1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := openBoundFEAT134Store(t)
			v4 := NewEventHubVersion(EventSchemaVersionV4, 16, 8)
			service := NewService(&fakeRuntime{}, store, NewEventHub(16, 8), nil, WithV4Events(v4))
			item := map[string]any{"id": test.lifecycleItem, "type": test.lifecycleType}
			if test.lifecycleType == "agentMessage" {
				item["text"] = ""
				item["phase"] = "commentary"
			}
			service.HandleNotification(RuntimeNotificationItemStarted, rawJSON(t, map[string]any{
				"threadId": testThreadID, "turnId": test.lifecycleTurn, "item": item,
			}))
			service.HandleNotification(RuntimeNotificationItemAgentMessageDelta, rawJSON(t, map[string]any{
				"threadId": testThreadID, "turnId": test.deltaTurn, "itemId": test.deltaItem, "delta": "synthetic",
			}))

			_, replay, _, cancel, err := service.SubscribeEventsV4(testSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			if len(replay) != 2 || replay[0].EventType != EventItemStarted || replay[1].EventType != EventItemAgentMessageDelta ||
				replay[1].TurnID != test.deltaTurn || replay[1].ItemID != test.deltaItem || replay[1].Payload.Delta == nil || *replay[1].Payload.Delta != "synthetic" {
				t.Fatalf("v4 reinterpreted native delta identity: %+v", replay)
			}
			_, legacy, _, cancelLegacy, err := service.SubscribeEvents(testSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancelLegacy()
			if len(legacy) != 2 || legacy[1].EventType != EventItemAgentMessageDelta || legacy[1].ItemID != test.deltaItem {
				t.Fatalf("v4 correlation changed legacy delta semantics: %+v", legacy)
			}
		})
	}
}

func openBoundFEAT134Store(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "host-home"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Reserve(Record{TaskID: testTaskID, AgentSessionID: testSessionID, Cwd: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindThread(testSessionID, testThreadID, "runtime-session", codex.MiniMaxModel, codex.MiniMaxProviderID); err != nil {
		t.Fatal(err)
	}
	return store
}

func compileAgentSessionEventV4Contract(t *testing.T) *jsonschema.Schema {
	t.Helper()
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate Agent session v4 contract test source")
	}
	contract, err := jsonschema.NewCompiler().Compile(filepath.Clean(filepath.Join(
		filepath.Dir(sourceFile), "..", "..", "api", "jsonschema", "agent-session-event-v4.schema.json",
	)))
	if err != nil {
		t.Fatalf("compile AgentSessionEventV4 JSON Schema: %v", err)
	}
	return contract
}

func validateFEAT134Event(t *testing.T, contract *jsonschema.Schema, event Event) {
	t.Helper()
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > maxV4EventDataBytes {
		t.Fatalf("retained v4 event exceeds the SSE data limit: %d", len(encoded))
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if err := contract.Validate(instance); err != nil {
		t.Fatalf("v4 event violates contract: %v\n%s", err, encoded)
	}
}
