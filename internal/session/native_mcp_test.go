package session

import (
	"encoding/json"
	"strings"
	"testing"

	native "github.com/36Dge/yijie-agent-host/internal/contracts/nativeconversationv6"
	"github.com/getkin/kin-openapi/openapi3"
)

func TestFEAT144NativeMcpPreservesIndexedTextAndAvailability(t *testing.T) {
	for _, tc := range []struct {
		name, result, kind string
		indexes            []int
		texts              []string
	}{
		{"absent", "", "absent", nil, nil},
		{"null", `,"result":null`, "null", nil, nil},
		{"empty", `,"result":{"content":[]}`, "empty", nil, nil},
		{"empty text", `,"result":{"content":[{"type":"text","text":""}]}`, "text", []int{0}, []string{""}},
		{"indexes", `,"result":{"content":[{"type":"text","text":"首段"},{"type":"image","data":"ordinary-placeholder"},{"type":"text","text":"后段"}]}`, "text", []int{0, 2}, []string{"首段", "后段"}},
		{"unsupported", `,"result":{"content":[{"type":"resource","resource":{"uri":"ordinary-placeholder"}}]}`, "unsupported", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"id":"native-tool","type":"mcpToolCall","server":"sorftime","tool":"product_detail","status":"completed","arguments":{"asin":"B07H9PZDQW","amz_site":"US"}` + tc.result + `}`)
			item, err := projectNativeItem(raw, "/workspace", false)
			if err != nil || item.Mcp == nil || string(item.Mcp.ResultKind) != tc.kind || len(item.Mcp.Texts) != len(tc.indexes) || item.Status == nil || string(*item.Status) != "completed" {
				t.Fatal("native result shape or status changed")
			}
			for i, block := range item.Mcp.Texts {
				if block.Index != tc.indexes[i] || block.Text != tc.texts[i] {
					t.Fatal("native index/text changed")
				}
			}
			if item.ArgumentsSummary == nil || *item.ArgumentsSummary != "ASIN: B07H9PZDQW · 站点: US" {
				t.Fatal("actual approved scope absent")
			}
			if item.ResultSummary != nil && *item.ResultSummary != "结果已接收" {
				t.Fatal("metadata became business content")
			}
		})
	}
}

func TestFEAT144NativeMcpBoundsCompleteObjectsWithoutFinalization(t *testing.T) {
	blocks := make([]any, 34)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "text", "text": strings.Repeat("正常资料", 10000)}
	}
	raw, _ := json.Marshal(map[string]any{"id": "native-tool", "type": "mcpToolCall", "server": "sorftime", "tool": "product_detail", "status": "completed", "result": map[string]any{"content": blocks}})
	item, err := projectNativeItem(raw, "/workspace", false)
	if err != nil || item.Mcp == nil || item.Availability != native.NativeItemAvailabilityPartial || item.Status == nil || string(*item.Status) != "completed" {
		t.Fatal("capacity changed native result")
	}
	bytes := 0
	for _, block := range item.Mcp.Texts {
		bytes += len(block.Text)
		if block.Index >= 32 {
			t.Fatal("native index limit absent")
		}
	}
	if bytes > nativeTextLimit {
		t.Fatal("complete object exceeds existing UTF-8 budget")
	}
	encoded, _ := json.Marshal(item)
	if strings.Contains(string(encoded), "finalized") {
		t.Fatal("projection synthesized a lifecycle event")
	}
}

func TestFEAT144LegacyWireKeepsClosedShapeAndSharedIdentity(t *testing.T) {
	s := NewService(&fakeRuntime{}, openBoundFEAT134Store(t), NewEventHub(32, 8), nil)
	s.HandleNotification(RuntimeNotificationItemCompleted, rawJSON(t, map[string]any{"threadId": testThreadID, "turnId": testTurnID, "item": map[string]any{"id": "mcp-item", "type": "mcpToolCall", "server": "sorftime", "tool": "product_detail", "status": "completed", "arguments": map[string]any{"asin": "B07H9PZDQW", "amz_site": "US"}, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "普通商品资料"}}}}}))
	_, events, _, cancel, err := s.SubscribeNativeEvents(testSessionID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if len(events) != 1 {
		t.Fatal("expected one native event")
	}
	// Both the individual item and the copy nested in a turn must use the
	// selected closed schema. Keep newer display metadata in the shared event.
	if events[0].Payload.Native.Item.ToolDisplay == nil {
		t.Fatal("missing native tool display")
	}
	source := events[0]
	sourceN := *source.Payload.Native
	sourceN.WillRetry = boolPointer(false)
	sourceN.Turn = &native.NativeTurn{Id: testTurnID, Items: []native.NativeItem{
		*sourceN.Item, {Id: "new-kind", Type: native.NativeItemTypeFileChange, Availability: native.NativeItemAvailabilityAvailable},
	}}
	source.Payload.Native = &sourceN
	for _, v := range []struct {
		version int
		path    string
		convert func(Event) Event
	}{
		{7, "native-conversation.yaml", LegacyNativeEvent},
		{8, "native-conversation-v2.yaml", NativeEventV8},
		{10, "native-conversation-v3.yaml", NativeEventV10},
	} {
		event := v.convert(source)
		doc, err := openapi3.NewLoader().LoadFromFile("../../api/openapi/" + v.path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(data, &value); err != nil {
			t.Fatal(err)
		}
		if err := doc.Components.Schemas["NativeEvent"].Value.VisitJSON(value); err != nil {
			t.Fatalf("wire v%d: %v", v.version, err)
		}
		n := event.Payload.Native
		if event.EventID != source.EventID || event.Sequence != source.Sequence || event.SchemaVersion != v.version ||
			n.Item.Id != "mcp-item" || n.Turn.Items[1].Id != "new-kind" || n.Turn.Items[1].Type != native.NativeItemTypeUnknown {
			t.Fatalf("wire v%d changed native identity or item compatibility", v.version)
		}
		if strings.Contains(string(data), "普通商品资料") != (v.version != 7) {
			t.Fatalf("wire v%d MCP text visibility", v.version)
		}
	}
	if source.Payload.Native.Turn.Items[0].ToolDisplay == nil || source.Payload.Native.Turn.Items[1].Type != native.NativeItemTypeFileChange ||
		source.Payload.Native.WillRetry == nil {
		t.Fatal("legacy projection mutated shared native facts")
	}
	if events[0].Payload.Native.Item.Mcp == nil {
		t.Fatal("legacy projection mutated the sole buffer")
	}
}

func TestFEAT144EmptyResultIsIndependentOfParameterAvailability(t *testing.T) {
	item, err := projectNativeItem(json.RawMessage(`{"id":"native-tool","type":"mcpToolCall","server":"sorftime","tool":"product_detail","status":"completed","arguments":{},"result":{"content":[]}}`), "/workspace", false)
	if err != nil || item.Mcp == nil || item.Mcp.ResultKind != native.Empty || item.Availability != native.NativeItemAvailabilityPartial {
		t.Fatal("parameter availability reclassified native empty content")
	}
}

func TestFEAT144McpJSONTransportLimitKeepsNativeCompletedHeader(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"id": "native-tool", "type": "mcpToolCall", "server": "sorftime", "tool": "product_detail", "status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Repeat("&", nativeTextLimit)}}}})
	item, err := projectNativeItem(raw, "/workspace", false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(item)
	if len(encoded) > maxRetainedEventDataBytes-(32<<10) || item.Id != "native-tool" || item.Status == nil || string(*item.Status) != "completed" || item.Availability != native.NativeItemAvailabilityPartial {
		t.Fatal("JSON capacity lost the native completion or exceeded transport")
	}
}
