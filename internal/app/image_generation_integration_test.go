package app

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	media "github.com/36Dge/yijie-agent-host/internal/contracts/mediageneration"
	"github.com/36Dge/yijie-agent-host/internal/imagegen"
	"github.com/36Dge/yijie-agent-host/internal/session"
	"github.com/google/uuid"
)

type countingImageProvider struct {
	calls   atomic.Int64
	prompt  string
	content []byte
}

func (p *countingImageProvider) Generate(_ context.Context, request imagegen.Request) (imagegen.Result, error) {
	p.calls.Add(1)
	if request.Prompt != p.prompt || request.Mode != imagegen.ModeTextToImage {
		return imagegen.Result{}, &imagegen.ProviderError{Code: imagegen.ErrorInvalidRequest}
	}
	return imagegen.Result{Bytes: p.content, MediaType: "image/png", Width: 1, Height: 1}, nil
}

// Replay an ordinary overlong image brief through each shipping transport.
// A follow-up sampling request or a native command item would be a regression.
func TestImageInputRejectionEndsNativeTurn(t *testing.T) {
	for _, profile := range []string{"minimax-m3-high-v1", codex.KimiK31ProfileID} {
		t.Run(profile, func(t *testing.T) {
			generateStep := int64(1)
			if profile == codex.KimiK31ProfileID {
				generateStep = 2
			}
			brief := strings.Repeat("蓝", 1737)
			validBrief := strings.Repeat("🟦", media.PromptMaxCharacters)
			var recovery atomic.Bool
			var requests, recoveryRequests atomic.Int64
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&body) != nil {
					t.Error("unexpected model request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				isNewTurn := recovery.Load()
				sequence, prompt, prefix := &requests, brief, "first-"
				if isNewTurn {
					sequence, prompt, prefix = &recoveryRequests, validBrief, "new-"
				}
				n := sequence.Add(1)
				if isNewTurn && n == generateStep+1 {
					writeMediaTestResponse(w, n+10, map[string]any{"id": "image-answer", "type": "message", "role": "assistant", "phase": "final_answer", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "图片已暂存。", "annotations": []any{}}}})
					return
				}
				encodedInput, _ := json.Marshal(media.GenerateInput{Prompt: prompt})
				name := "mcp__yijie_media__generate_image"
				args := string(encodedInput)
				switch {
				case n > generateStep:
					t.Error("model was allowed to continue after the rejected call")
					w.WriteHeader(http.StatusBadRequest)
					return
				case n < generateStep:
					name, args = "tool_search", `{"query":"yijie_media generate_image","limit":2}`
				case profile == codex.KimiK31ProfileID:
					var definition string
					items, _ := body["input"].([]any)
					for _, raw := range items {
						item, _ := raw.(map[string]any)
						if item["type"] == "function_call_output" && item["call_id"] == prefix+"tool_search" {
							output, _ := json.Marshal(item["output"])
							definition = string(output)
						}
					}
					if !strings.Contains(definition, "mcp__yijie_media__generate_image") || !strings.Contains(definition, "1500 Unicode characters") {
						t.Error("deferred tool discovery omitted the character limit")
					}
					name = "exec"
					// A harmless working-directory lookup queued in the same
					// cell must not execute after the image input is rejected.
					source := "text(await tools.mcp__yijie_media__generate_image(" + args + "));"
					if !isNewTurn {
						source += " text(await tools.exec_command({cmd:'pwd'}));"
					}
					b, _ := json.Marshal(map[string]string{"input": source})
					args = string(b)
				default:
					tools, _ := json.Marshal(body["tools"])
					if !strings.Contains(string(tools), media.ToolDescription) {
						t.Error("direct tool declaration omitted the character limit")
					}
				}
				writeMediaTestResponse(w, requests.Load()+recoveryRequests.Load(), map[string]any{"id": prefix + name, "type": "function_call", "call_id": prefix + name, "name": name, "arguments": args})
			}))
			t.Cleanup(model.Close)
			var content bytes.Buffer
			if err := png.Encode(&content, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
				t.Fatal(err)
			}
			provider := &countingImageProvider{prompt: validBrief, content: content.Bytes()}
			fixture := newMediaTestRuntime(t, model.URL, session.WithImageGenerator(provider))
			ctx := codex.WithPermissionMode(codex.WithModelProfile(t.Context(), profile), codex.PermissionAsk)
			record, err := fixture.service.StartSession(ctx, session.StartSessionInput{TaskID: uuid.NewString(), Cwd: fixture.cwd})
			if err != nil {
				t.Fatal(err)
			}
			turnID := runImageTestTurn(t, fixture, ctx, record, brief, "interrupted")
			if provider.calls.Load() != 0 || requests.Load() != generateStep {
				t.Fatalf("provider=%d model=%d", provider.calls.Load(), requests.Load())
			}
			_, events, _, cancel, err := fixture.service.SubscribeNativeEvents(record.AgentSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			imageItems := map[string]bool{}
			for _, event := range events {
				if event.TurnID != turnID || event.Payload.Native == nil {
					continue
				}
				item := event.Payload.Native.Item
				if item == nil {
					continue
				}
				if item.Type == "commandExecution" {
					t.Fatal("unexpected local command")
				}
				if item.Mcp != nil && item.Mcp.Server != nil && *item.Mcp.Server == "yijie_media" {
					imageItems[item.Id] = true
					if item.ArgumentsSummary == nil || !strings.Contains(*item.ArgumentsSummary, "1737") || !strings.Contains(*item.ArgumentsSummary, "1500") {
						t.Error("observed tool item omitted the input diagnosis")
					}
					if item.ToolDisplay == nil || item.ToolDisplay.Title == nil || !strings.Contains(*item.ToolDisplay.Title, "1737") {
						t.Error("desktop activity title omitted the input diagnosis")
					}
				}
			}
			if len(imageItems) != 1 {
				t.Fatalf("observed image calls: %d", len(imageItems))
			}
			recovery.Store(true)
			validTurn := runImageTestTurn(t, fixture, ctx, record, validBrief, "completed")
			_, artifacts, _, release, err := fixture.service.SubscribeEventsV3(record.AgentSessionID, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			release()
			deliveries := 0
			for _, event := range artifacts {
				if event.TurnID == validTurn && event.EventType == session.EventItemArtifactCompleted {
					deliveries++
					id := event.Payload.ArtifactID
					data, err := fixture.service.ReadArtifact(record.AgentSessionID, id, session.ArtifactContent)
					if err != nil || !bytes.Equal(data.Bytes, content.Bytes()) {
						t.Fatal("new turn did not deliver the expected PNG", err)
					}
					ack := session.ArtifactAcknowledgement{AckID: uuid.NewString(), SHA256: data.SHA256, SizeBytes: int64(len(data.Bytes)), LocalCommittedAt: time.Now().UTC()}
					if _, err := fixture.service.AcknowledgeArtifact(record.AgentSessionID, id, ack); err != nil || fixture.spool.Status(record.AgentSessionID, id) != "committed" {
						t.Fatal("image delivery acknowledgement failed", err)
					}
				}
			}
			if provider.calls.Load() != 1 || deliveries != 1 || recoveryRequests.Load() != generateStep+1 {
				t.Fatalf("new turn provider=%d deliveries=%d model=%d", provider.calls.Load(), deliveries, recoveryRequests.Load())
			}

		})
	}
}

func runImageTestTurn(t *testing.T, fixture *mediaTestRuntime, ctx context.Context, record session.Record, brief, wantStatus string) string {
	t.Helper()
	turn, err := fixture.service.StartTurnV2(ctx, session.StartTurnV2Input{AgentSessionID: record.AgentSessionID, OperationID: uuid.NewString(), PermissionMode: codex.PermissionAsk, ReasoningEffort: "high", ContentBlocks: []session.TurnContentBlock{{Type: "text", Text: "画一只浅蓝色的杯子。"}}})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.After(30 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
wait:
	for {
		select {
		case status := <-fixture.done:
			if status != wantStatus {
				t.Fatalf("native terminal %q", status)
			}
			break wait
		case <-tick.C:
			for _, approval := range fixture.runtime.ListRuntimeApprovals(record.CodexThreadID) {
				if approval.Status != "pending" {
					continue
				}
				var args struct {
					Prompt    string
					Reference *bool `json:"use_current_reference"`
				}
				if approval.Kind != "permissions" || approval.Reason != `Allow the yijie_media MCP server to run tool "generate_image"?` || json.Unmarshal([]byte(approval.Scope), &args) != nil || args.Prompt != brief || args.Reference == nil || *args.Reference {
					t.Fatal("unexpected tool approval")
				}
				if _, err := fixture.runtime.DecideRuntimeApproval(ctx, record.CodexThreadID, approval.ID, "approve_once"); err != nil {
					t.Fatal(err)
				}
			}
		case <-deadline:
			_ = fixture.service.InterruptTurn(ctx, record.AgentSessionID, turn.ID, session.TraceContext{})
			t.Fatal("image test turn did not reach its terminal state")
		}
	}
	return turn.ID
}
