package codex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func configureAccountFixture(t *testing.T, c *Config) {
	t.Helper()
	root := filepath.Dir(c.CodexHome)
	c.PersonalAccount = true
	c.CodexHome = filepath.Join(root, "application", "accounts", "owner", "tenant", "runtime")
	operator := filepath.Join(root, "operator", "environment")
	for _, dir := range []string{c.CodexHome, filepath.Join(operator, "providers")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("YIJIE_PERSONAL_HOME", operator)
	t.Setenv("YIJIE_MINIMAX_API_KEY_FILE", filepath.Join(operator, "providers", "model"))
}

func TestDailyPermissionModesUseTheSameApprovalPolicy(t *testing.T) {
	for _, personal := range []bool{false, true} {
		manager := &Manager{config: Config{PersonalAccount: personal, RuntimePermissionsEnabled: true}}
		for _, mode := range []PermissionMode{PermissionAsk, PermissionAuto, PermissionFull} {
			ctx := WithPermissionMode(context.Background(), mode)
			approval, reviewer, _, err := permissionPolicy(mode)
			turn, e := manager.turnPermissions(ctx)
			p, _, r, te := manager.threadPermissions(ctx)
			if err != nil || e != nil || te != nil || *turn.ApprovalPolicy != approval || *turn.ApprovalsReviewer != reviewer || *p != approval || *r != reviewer {
				t.Fatal("permission selection differs", mode, personal)
			}
			if personal && (turn.Permissions != scopedProfile(mode) || turn.SandboxPolicy != nil) {
				t.Fatal("account resource exclusions missing")
			}
		}
	}
}

func TestAccountFullUsesNativeApprovalForOrdinaryPromptTool(t *testing.T) {
	server, calls := ordinarySearchMCP(t, true)
	h := newNativeToolsHarness(t, func(_ *nativeToolsHarness, body map[string]any, step int64) map[string]any {
		switch step {
		case 1:
			return feat164AuxTool("", "tool_search", "sample-search", map[string]any{"query": "ordinary sample lookup", "limit": 1})
		case 2:
			return feat164AuxTool("", "exec", "sample-call", map[string]any{"input": "text(await tools.mcp__ordinary__lookup_value({key: 'blue'}));"})
		}
		if step != 3 || !strings.Contains(nativeToolsOutput(body, "sample-call"), "blue = 42") {
			t.Error("missing result from the ordinary MCP server")
		}
		return feat164AuxText("Local lookup complete.")
	}, toolSearchConfig, func(c *Config) { configureAccountFixture(t, c) })
	ordinary := map[string]any{
		"url": server.URL, "enabled": true, "default_tools_approval_mode": "approve",
		"tools": map[string]any{"lookup_value": map[string]any{"approval_mode": "prompt"}},
	}
	ctx := WithMarketPrepared(feat164AuxCtx(), &MarketPrepared{Config: map[string]any{"mcp_servers": map[string]any{"ordinary": ordinary}}})
	thread, err := h.manager.StartThread(ctx, h.cwd)
	if err != nil {
		t.Fatal(err)
	}
	h.turnInMode(t, KimiK31ProfileID, thread.ID, "Read the ordinary local sample with full access.", PermissionFull)
	if calls.Load() != 1 || len(h.manager.ListRuntimeApprovals(thread.ID)) != 0 {
		t.Fatal("expected one local delivery without a user approval")
	}
}

// Exercises the pinned Runtime with only ordinary local files and a loopback
// service. The local provider requests each normal tool once on the same thread.
func TestDailyIdentityPermissionChangesOnLoadedThread(t *testing.T) {
	for _, personal := range []bool{false, true} {
		t.Run(fmt.Sprintf("account_%t", personal), func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "platform-ready") }))
			defer endpoint.Close()
			var outputDir string
			h := newNativeToolsHarness(t, func(h *nativeToolsHarness, body map[string]any, n int64) map[string]any {
				switch n {
				case 1, 5:
					file := fmt.Sprintf("note-%d.txt", n)
					return feat164AuxTool("", "apply_patch", fmt.Sprintf("edit_%d", n), map[string]any{
						"input": "*** Begin Patch\n*** Add File: " + file + "\n+hello\n*** End Patch\n"})
				case 3:
					command := "/usr/bin/curl --silent --show-error --fail --max-time 4 " + endpoint.URL + " -o '" + filepath.Join(outputDir, "status.txt") + "'"
					if os.Getenv("YIJIE_VERIFY_PUBLIC_HTTPS") == "true" {
						command += " && /usr/bin/curl --silent --show-error --fail --max-time 12 -o /dev/null -w '%{http_code}' https://example.com/ > '" + filepath.Join(outputDir, "public-status.txt") + "'"
					}
					return feat164AuxTool("", "exec_command", "fetch", map[string]any{"cmd": command})
				default:
					return feat164AuxText("已完成。")
				}
			}, func(c *Config) {
				c.InteractionToolsEnabled = true
				root := filepath.Dir(c.CodexHome)
				outputDir = filepath.Join(root, "user-documents")
				if err := os.MkdirAll(outputDir, 0700); err != nil {
					t.Fatal(err)
				}
				if personal {
					configureAccountFixture(t, c)
				}
			})
			ctx := WithModelProfile(context.Background(), "minimax-m3-high-v1")
			cwd := h.cwd
			if personal {
				base := filepath.Dir(h.manager.config.CodexHome)
				cwd = filepath.Join(base, "chat", "chat-workspaces", "tenant", "owner", "workspace")
				if err := os.MkdirAll(cwd, 0700); err != nil {
					t.Fatal(err)
				}
			}
			thread, err := h.manager.StartThread(ctx, cwd)
			if err != nil {
				t.Fatal("open", err)
			}
			for i, mode := range []PermissionMode{PermissionAsk, PermissionFull, PermissionAuto} {
				modeCtx := WithPermissionMode(ctx, mode)
				input, _ := TextUserInput([]string{"写入第一份工作空间笔记。", "查询本机服务并将结果保存到授权目录。", "写入第二份工作空间笔记。"}[i])
				turn, err := h.manager.StartTurnV2(modeCtx, thread.ID, []UserInput{input}, "high")
				if err != nil {
					t.Fatal("turn", mode, err)
				}
				status, _, err := h.notifications.waitForTurn(turn.ID, 25*time.Second)
				if status != "completed" || err != nil {
					t.Fatal(mode, status, err)
				}
			}
			expected := map[string]string{filepath.Join(cwd, "note-1.txt"): "hello\n", filepath.Join(outputDir, "status.txt"): "platform-ready", filepath.Join(cwd, "note-5.txt"): "hello\n"}
			if os.Getenv("YIJIE_VERIFY_PUBLIC_HTTPS") == "true" {
				expected[filepath.Join(outputDir, "public-status.txt")] = "200"
			}
			for path, want := range expected {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != want {
					t.Fatal(filepath.Base(path), err)
				}
			}
		})
	}
}

func TestAccountScheduledDraftContinuesInOriginalInputOnlyThread(t *testing.T) {
	h := newNativeToolsHarness(t, func(_ *nativeToolsHarness, body map[string]any, n int64) map[string]any {
		tools, _ := body["tools"].([]any)
		// The paired MiniMax transport uses auto with an empty tool list. The
		// Runtime additionally enforces its input-only policy on every turn.
		text, _ := body["text"].(map[string]any)
		format, _ := text["format"].(map[string]any)
		if len(tools) != 0 || body["tool_choice"] != "auto" || format["type"] != "json_schema" || format["schema"] == nil {
			t.Error("draft provider request lost its fixed output schema or empty tool list")
		}
		if n == 1 {
			return feat164AuxText(`{"schema_version":1,"kind":"needs_clarification","missing_fields":["time_zone"],"question":"使用哪个时区？"}`)
		}
		return feat164AuxText(`{"schema_version":1,"kind":"candidate","name":"库存自查","content":"核对库存","schedule":{"frequency":"daily","time_zone":"Asia/Shanghai","local_time":"09:00"},"target":{"mode":"dedicated_chat"}}`)
	}, func(c *Config) { c.InteractionToolsEnabled = true; configureAccountFixture(t, c) })
	const workspace = "17900000-0000-4000-8000-000000000002"
	dir := filepath.Join(filepath.Dir(h.manager.config.CodexHome), "chat", "scheduled-workspaces", "tenant", "owner", workspace)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := WithScheduledDraft(WithModelProfile(context.Background(), "minimax-m3-high-v1"), workspace)
	thread, err := h.manager.StartThread(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, question := range []string{"每天九点提醒我核对库存。", "使用北京时间。"} {
		input, _ := TextUserInput(question)
		turn, err := h.manager.StartTurnV2(ctx, thread.ID, []UserInput{input}, "high")
		if err != nil {
			t.Fatal(err)
		}
		status, _, err := h.notifications.waitForTurn(turn.ID, 20*time.Second)
		if err != nil || status != "completed" {
			t.Fatal(status, err)
		}
	}
	if h.calls.Load() != 2 {
		t.Fatal("unexpected local provider count", h.calls.Load())
	}
}
