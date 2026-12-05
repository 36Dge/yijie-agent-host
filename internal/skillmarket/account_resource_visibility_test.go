package skillmarket

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/skillmarketv2"
)

// Inspect the catalogue in the actual model request, including the two states
// in which the marketplace can display an offer that the model cannot use.
func TestFEAT174AccountSkillModelCatalogueRequiresEnabledInstall(t *testing.T) {
	const id = "yijie.traffic-advertising.etsy-seo-optimizer"
	steps := make(chan skillReadStep, 1)
	s, runtime, cfg := nativeServiceForProfile(t, true, skillReadProvider(t, steps))
	cwd := filepath.Join(filepath.Dir(cfg.HostHome), "chat", "chat-workspaces", "tenant", "owner", "catalogue")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	var e entry
	if err := s.get("entries", id, &e); err != nil {
		t.Fatal(err)
	}
	prefix := "\n- " + e.Selected.PluginName + ":"
	for _, stage := range []string{"before_install", "installed_disabled", "installed_enabled"} {
		switch stage {
		case "installed_disabled":
			mutate(t, s, id, wire.MutationKindInstall)
			mutate(t, s, id, wire.MutationKindDisable)
		case "installed_enabled":
			mutate(t, s, id, wire.MutationKindEnable)
		}
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ctx = codex.WithPermissionMode(codex.WithModelProfile(ctx, codex.KimiK31ProfileID), codex.PermissionAsk)
			thread, err := runtime.StartThread(ctx, cwd)
			if err != nil {
				t.Fatal(err)
			}
			seen := make(chan bool, 1)
			steps <- func(items []map[string]json.RawMessage) map[string]any {
				visible := false
				for _, item := range items {
					var role string
					if json.Unmarshal(item["role"], &role) != nil || role != "developer" {
						continue
					}
					var blocks []struct{ Text string }
					if json.Unmarshal(item["content"], &blocks) != nil {
						continue
					}
					for _, block := range blocks {
						if strings.Contains(block.Text, prefix) {
							visible = true
						}
					}
				}
				seen <- visible
				return skillReadComplete()
			}
			msg, _ := codex.TextUserInput("请简要说明商品上架准备。")
			turn, err := runtime.StartTurnV2(ctx, thread.ID, []codex.UserInput{msg}, "max")
			if err != nil {
				t.Fatal(err)
			}
			waitSkillReadTurn(t, ctx, runtime, thread.ID, turn.ID)
			select {
			case visible := <-seen:
				if visible != (stage == "installed_enabled") {
					t.Fatal("incorrect model catalogue", stage, visible)
				}
				t.Log("model-visible", visible)
			default:
				t.Fatal("no model request was observed")
			}
		})
	}
}
