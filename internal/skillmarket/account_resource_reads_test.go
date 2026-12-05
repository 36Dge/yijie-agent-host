package skillmarket

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	contract "github.com/36Dge/yijie-agent-host/internal/contracts"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/skillmarketv2"
)

type skillReadStep func([]map[string]json.RawMessage) map[string]any

// Only model decisions use loopback. Installation, selection, discovery,
// shell commands, the macOS sandbox and the returned file bytes are real.
func skillReadProvider(t *testing.T, steps <-chan skillReadStep) http.HandlerFunc {
	t.Helper()
	var calls atomic.Uint64
	return func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Input []map[string]json.RawMessage }
		if r.Method != "POST" || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "unexpected verification request", http.StatusBadRequest)
			t.Error("unexpected local request")
			return
		}
		var item map[string]any
		select {
		case step := <-steps:
			item = step(request.Input)
		default:
			http.Error(w, "no further verification step", http.StatusBadRequest)
			t.Error("unexpected continuation")
			return
		}
		id := fmt.Sprintf("skill_read_%d", calls.Add(1))
		item["id"] = "item_" + id
		response := map[string]any{"id": id, "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []any{
			map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}},
			map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item},
			map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
			map[string]any{"type": "response.completed", "response": response},
		} {
			raw, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", raw)
			w.(http.Flusher).Flush()
		}
	}
}

func readSkillCommand(id, command string) map[string]any {
	args, _ := json.Marshal(map[string]any{"cmd": command, "max_output_tokens": 12000})
	return map[string]any{"type": "function_call", "name": "exec_command", "call_id": id, "arguments": string(args)}
}

func skillReadOutput(items []map[string]json.RawMessage, id string) string {
	for i := len(items) - 1; i >= 0; i-- {
		var call, kind string
		_ = json.Unmarshal(items[i]["call_id"], &call)
		_ = json.Unmarshal(items[i]["type"], &kind)
		if kind == "function_call_output" && call == id {
			return string(items[i]["output"])
		}
	}
	return ""
}

func shellReadPath(path string) string { return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'" }

func TestFEAT174AccountInstalledSkillResourceReads(t *testing.T) {
	steps := make(chan skillReadStep, 3)
	s, runtime, cfg := nativeServiceForProfile(t, true, skillReadProvider(t, steps))
	account := filepath.Dir(cfg.HostHome)
	cwd := filepath.Join(account, "chat", "chat-workspaces", "tenant", "owner", "skill audit")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}

	// These files and the script are from the distributed marketplace.
	type resourceCase struct{ id, resource, prompt, descriptionHint string }
	cases := []resourceCase{
		{"yijie.sourcing-selection.sales-negotiator", "rules/closing-techniques.md", "怎样判断采购谈判能否成交？", "sales negotiation strategist"},
		{"yijie.traffic-advertising.product-description-generator", "scripts/generate_description.py", "为一只棉布袋写一段商品描述。", "Generate SEO-optimized product descriptions"},
		{"yijie.traffic-advertising.etsy-seo-optimizer", "templates/listing_optimization_checklist.md", "帮我准备 Etsy 商品上架检查清单。", "Optimizes Etsy listing SEO"},
		{"yijie.store-operations.invoice-generator", "NOTICE.md", "请介绍订单开票流程。", "branded PDF invoices"},
	}
	for _, c := range cases {
		mutate(t, s, c.id, wire.MutationKindInstall)
	}
	files := sourceFiles{
		"SKILL.md":                []byte("---\nname: packaging-notes\ndescription: Choose reusable packaging for product shipments.\n---\n\nRead references/packaging.md for material guidance.\n"),
		"references/packaging.md": []byte("Use a reusable cotton sleeve.\n"),
	}
	data := ordinaryZip(t, "", files)
	imported, err := s.Import(context.Background(), importInput("packaging-notes.zip", data), data)
	if err != nil {
		t.Fatal(err)
	}
	runOperation(t, s, imported.OperationId)
	cases = append(cases, resourceCase{imported.SkillId, "references/packaging.md", "怎样选择商品包装？", "Choose reusable packaging"})

	for _, c := range cases {
		var e entry
		if err := s.get("entries", c.id, &e); err != nil {
			t.Fatal(err)
		}
		for _, explicit := range []bool{true, false} {
			t.Run(c.id+fmt.Sprintf("/explicit=%t", explicit), func(t *testing.T) {
				mode := codex.PermissionAsk
				if explicit {
					mode = codex.PermissionFull
				}
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				ctx = codex.WithPermissionMode(codex.WithModelProfile(ctx, codex.KimiK31ProfileID), mode)
				state, err := s.readState(ctx, e)
				if err != nil || !state.EffectiveEnabled || len(state.Skills) != 1 || state.Skills[0].Path == nil {
					t.Fatal("installation unavailable", err)
				}
				path := string(*state.Skills[0].Path)
				if !strings.HasPrefix(path, filepath.Join(account, "runtime", "plugins", "cache")+string(os.PathSeparator)) {
					t.Fatal("expected native installed path")
				}
				resource := filepath.Join(filepath.Dir(path), c.resource)
				var want, mainHash string
				for _, f := range e.Selected.Files {
					if f.Path == c.resource {
						want = f.Sha256
					}
					if f.Path == "SKILL.md" {
						mainHash = f.Sha256
					}
				}
				if want == "" || mainHash == "" {
					t.Fatal("missing published resource digest")
				}
				thread, err := runtime.StartThread(ctx, cwd)
				if err != nil {
					t.Fatal(err)
				}
				msg, err := codex.TextUserInput(c.prompt)
				if err != nil {
					t.Fatal(err)
				}
				inputs := []codex.UserInput{msg}
				if explicit {
					selected, err := s.ResolveSelectedSkillsInDirectory(ctx, []contract.SelectedSkillRef{{Id: c.id, Version: e.Selected.ContentVersion}}, cwd)
					if err != nil || len(selected) != 1 {
						t.Fatal("selected-skill resolution", err)
					}
					inputs = append(inputs, selected...)
				}
				stepID := "read_main"
				steps <- func(items []map[string]json.RawMessage) map[string]any {
					// Use the location supplied to the model. Automatic matching
					// receives only catalogue metadata before the first tool read.
					var matched string
					var injected bool
					for _, item := range items {
						var contents []struct{ Text string }
						_ = json.Unmarshal(item["content"], &contents)
						for _, content := range contents {
							for _, line := range strings.Split(content.Text, "\n") {
								if strings.HasPrefix(line, "- ") && strings.Contains(line, c.descriptionHint) {
									if _, loc, ok := strings.Cut(line, "(file: "); ok {
										matched = strings.TrimSuffix(loc, ")")
									}
								}
							}
							if prefix, body, ok := strings.Cut(content.Text, "</path>\n"); ok && strings.HasPrefix(prefix, "<skill>") && strings.HasSuffix(prefix, "<path>"+path) {
								injected = true
								if digest([]byte(strings.TrimSuffix(body, "\n</skill>"))) != mainHash {
									t.Error("injected instructions differ from the installed release")
								}
							}
						}
					}
					if matched != path || explicit != injected {
						t.Errorf("matching catalogue path=%t injected=%t expected explicit=%t", matched == path, injected, explicit)
						// Still check the independent filesystem assertions against
						// the path confirmed by the installation service.
						matched = path
					}
					return readSkillCommand(stepID, "/usr/bin/shasum -a 256 "+shellReadPath(matched)+" && /bin/cat "+shellReadPath(matched))
				}
				steps <- func(items []map[string]json.RawMessage) map[string]any {
					result := skillReadOutput(items, stepID)
					if !strings.Contains(result, mainHash) || !strings.Contains(result, "description:") {
						t.Errorf("native shell did not read the installed main instructions: %.240s", result)
					}
					command := "/usr/bin/shasum -a 256 " + shellReadPath(resource)
					if c.resource == "scripts/generate_description.py" {
						command += " && /usr/bin/python3 -B " + shellReadPath(resource) + " --product 'Cotton tote' --platform amazon --features Cotton --benefits Reusable --output skill-result.md && /usr/bin/head -n 1 skill-result.md"
					}
					if c.id == imported.SkillId {
						// Open this synthetic text fixture without writing or truncating.
						probe := "import os, sys\ntry:\n fd = os.open(sys.argv[1], os.O_WRONLY)\nexcept PermissionError:\n print('read-only payload')\nelse:\n os.close(fd)\n raise SystemExit('unexpected writable payload')"
						command += " && /usr/bin/python3 -B -c " + shellReadPath(probe) + " " + shellReadPath(resource)
					}
					return readSkillCommand("read_resource", command)
				}
				observed := make(chan struct{})
				steps <- func(items []map[string]json.RawMessage) map[string]any {
					out := skillReadOutput(items, "read_resource")
					if !strings.Contains(out, want) {
						t.Errorf("installed resource did not match the published digest for %s: %.240s", c.resource, out)
					}
					if c.resource == "scripts/generate_description.py" && !strings.Contains(out, "# Amazon Listing: Cotton tote") {
						t.Error("installed script did not produce its result")
					}
					if c.id == imported.SkillId && !strings.Contains(out, "read-only payload") {
						t.Error("the kernel did not enforce read-only access to the imported resource")
					}
					close(observed)
					return skillReadComplete()
				}
				turn, err := runtime.StartTurnV2(ctx, thread.ID, inputs, "max")
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-observed:
				case <-ctx.Done():
					t.Fatal("did not receive native command results", ctx.Err())
				}
				waitSkillReadTurn(t, ctx, runtime, thread.ID, turn.ID)
			})
		}
	}
}

// The final message is sent only after the real tool output was checked.
func skillReadComplete() map[string]any {
	return map[string]any{"type": "message", "role": "assistant", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": "Resource verification complete."}}}
}

func waitSkillReadTurn(t *testing.T, ctx context.Context, runtime *codex.Manager, thread, turn string) {
	t.Helper()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
		status, err := runtime.ReadThreadStatus(ctx, thread)
		if err != nil {
			t.Fatal(err)
		}
		if status == "systemError" {
			t.Fatal(status)
		}
		if status != "idle" {
			continue
		}
		history, err := runtime.ReadThread(ctx, thread)
		if err != nil {
			if strings.Contains(err.Error(), "not materialized yet") {
				continue
			}
			t.Fatal(err)
		}
		var h struct{ Turns []struct{ ID, Status string } }
		if err = json.Unmarshal(history, &h); err != nil {
			t.Fatal(err)
		}
		if len(h.Turns) == 0 {
			continue
		}
		last := h.Turns[len(h.Turns)-1]
		if last.ID != turn {
			continue
		}
		switch last.Status {
		case "completed":
			return
		case "failed", "interrupted":
			t.Fatalf("turn %s", last.Status)
		}
	}
}
