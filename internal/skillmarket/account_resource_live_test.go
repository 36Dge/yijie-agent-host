//go:build yijie_skill_live && darwin

package skillmarket

import (
	"context"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	contract "github.com/36Dge/yijie-agent-host/internal/contracts"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/skillmarketv2"
)

func meteredSkillService(t *testing.T, signals *skillTurnSignals) (*Service, *codex.Manager, Config) {
	t.Helper()
	meter, err := url.Parse(os.Getenv("YIJIE_ACCOUNT_SKILL_LIVE_METER"))
	if err != nil || meter.Scheme != "http" || meter.Hostname() != "127.0.0.1" || meter.Port() == "" || meter.Path != "/v1" || meter.User != nil || meter.RawQuery != "" || meter.Fragment != "" {
		t.Fatal("a separately authorized loopback meter is required")
	}
	if _, _, err = net.SplitHostPort(meter.Host); err != nil {
		t.Fatal("invalid meter address")
	}
	keyPath := os.Getenv("YIJIE_ACCOUNT_SKILL_LIVE_KEY_FILE")
	real, err := filepath.EvalSymlinks(keyPath)
	if err != nil || !filepath.IsAbs(keyPath) || real != keyPath {
		t.Fatal("private provider source unavailable")
	}
	info, err := os.Lstat(keyPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() <= 0 || info.Size() > 16<<10 {
		t.Fatal("invalid private provider source")
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal("provider credential unavailable")
	}
	return configuredNativeService(t, true, func(c *codex.Config) {
		c.MiniMax.APIKey = strings.TrimSpace(string(key))
		c.PermissionVerificationBaseURL = meter.String()
	}, signals.observe)
}

func checkSkillEligibility(t *testing.T, s *Service, r *codex.Manager, cwd, id, stage string, installed, enabled bool) visibilitySample {
	t.Helper()
	ctx := context.Background()
	catalog, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var skill *wire.Skill
	for i := range catalog.Skills {
		if catalog.Skills[i].Id == id {
			skill = &catalog.Skills[i]
			break
		}
	}
	if skill == nil {
		t.Fatal("missing marketplace offer", id)
	}
	var e entry
	if err = s.get("entries", id, &e); err != nil {
		t.Fatal(err)
	}
	list, err := r.ListSkills(ctx, []string{cwd}, true)
	if err != nil || len(list) != 1 {
		t.Fatal("native discovery unavailable", err)
	}
	visible := false
	for _, item := range list[0].Skills {
		if strings.HasPrefix(item.Name, e.Selected.PluginName+":") && item.Enabled {
			visible = true
		}
	}
	wantState := wire.InstallStateNotInstalled
	if installed {
		wantState = wire.InstallStateInstalled
	}
	sample := visibilitySample{Stage: stage, InstallationState: string(skill.InstallationState), EffectiveEnabled: skill.Enabled, MarketplaceRuntimeVisible: skill.RuntimeVisible, EnabledInDiscovery: visible}
	if skill.InstallationState != wantState || skill.Enabled != enabled || skill.RuntimeVisible != enabled || visible != enabled {
		t.Fatalf("incorrect installation/visibility during %s: %+v", stage, sample)
	}
	return sample
}

// Manual acceptance only. The isolated account uses normal installation and
// enablement. The negative control uses the original exhausted ledger and a
// local-only verification credential, with no provider requests.
func TestAccountSkillLiveSelection(t *testing.T) {
	evidence := os.Getenv("YIJIE_ACCOUNT_SKILL_EVIDENCE_DIR")
	if !filepath.IsAbs(evidence) {
		t.Fatal("persistent evidence directory required before starting a turn")
	}
	if err := os.MkdirAll(evidence, 0700); err != nil {
		t.Fatal(err)
	}
	signals := new(skillTurnSignals)
	s, r, cfg := meteredSkillService(t, signals)
	account := filepath.Dir(cfg.HostHome)
	cwd := filepath.Join(account, "chat", "chat-workspaces", "tenant", "owner", "synthetic shop")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	cases := []skillAuditCase{
		{ID: "yijie.sourcing-selection.sales-negotiator", Resource: "rules/closing-techniques.md", RequiredHeadings: []string{"The Closing Mindset"}, Prompt: "一个虚构企业采购方说还要再考虑。请读取本轮所选技能中讨论成交时机的随包规则，逐字给出该规则里第一个三级英文标题，再用一句中文建议下一步。只查本地材料，无需生成文件。", Explicit: true},
		{ID: "yijie.traffic-advertising.etsy-seo-optimizer", Resource: "templates/listing_optimization_checklist.md", RequiredHeadings: []string{"Etsy Listing Optimization Checklist", "📋 Keyword Research"}, Prompt: "我准备在 Etsy 上架一只虚构的棉布袋。请从本地已有的上架优化清单模板中逐字列出文档一级标题和第一个二级标题，再用一句中文说明应该先做什么。只需查本地原始材料，不联网、不创建文件。"},
	}
	eligibility := make(map[string][]visibilitySample)
	for _, c := range cases {
		samples := []visibilitySample{checkSkillEligibility(t, s, r, cwd, c.ID, "before_install", false, false)}
		mutate(t, s, c.ID, wire.MutationKindInstall)
		mutate(t, s, c.ID, wire.MutationKindDisable)
		samples = append(samples, checkSkillEligibility(t, s, r, cwd, c.ID, "installed_disabled", true, false))
		mutate(t, s, c.ID, wire.MutationKindEnable)
		eligibility[c.ID] = append(samples, checkSkillEligibility(t, s, r, cwd, c.ID, "installed_enabled", true, true))
	}
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			ctx = codex.WithPermissionMode(codex.WithModelProfile(ctx, "minimax-m3-high-v1"), codex.PermissionAsk)
			var e entry
			if err := s.get("entries", c.ID, &e); err != nil {
				t.Fatal(err)
			}
			state, err := s.readState(ctx, e)
			if err != nil || !state.EffectiveEnabled || !state.ManifestValid || state.CacheState != "valid" || !state.UserConfigPresent || state.CacheVersion == nil || *state.CacheVersion != e.Selected.NativePackageVersion || len(state.Skills) != 1 || state.Skills[0].Path == nil || !state.Skills[0].Enabled {
				t.Fatal("an enabled, installed skill of the selected version is required")
			}
			entry := string(*state.Skills[0].Path)
			relative, err := filepath.Rel(account, entry)
			if err != nil || !strings.HasPrefix(relative, "runtime/plugins/cache/") {
				t.Fatal("unexpected skill installation")
			}
			record := skillLiveReceipt{Model: "MiniMax-M3", SkillID: c.ID, NativeSkillName: state.Skills[0].Name, ContentVersion: e.Selected.ContentVersion, NativePackageVersion: *state.CacheVersion, InstalledEntrypoint: relative, TestedResource: c.Resource, UserPrompt: c.Prompt, Visibility: eligibility[c.ID]}
			for _, f := range e.Selected.Files {
				if f.Path == c.Resource {
					record.ReleaseSHA256 = f.Sha256
				}
			}
			data, err := os.ReadFile(filepath.Join(filepath.Dir(entry), c.Resource))
			if err != nil || digest(data) != record.ReleaseSHA256 {
				t.Fatal("resource differs from the release")
			}
			record.InstalledSHA256 = digest(data)
			thread, err := r.StartThread(ctx, cwd)
			if err != nil {
				t.Fatal(err)
			}
			record.ThreadID = thread.ID
			msg, err := codex.TextUserInput(c.Prompt)
			if err != nil {
				t.Fatal(err)
			}
			inputs := []codex.UserInput{msg}
			if c.Explicit {
				selected, err := s.ResolveSelectedSkillsInDirectory(ctx, []contract.SelectedSkillRef{{Id: c.ID, Version: e.Selected.ContentVersion}}, cwd)
				if err != nil || len(selected) != 1 {
					t.Fatal("explicit selection failed", err)
				}
				record.StructuredSkillInputs = len(selected)
				inputs = append(inputs, selected...)
			}
			turn, err := r.StartTurnV2(ctx, thread.ID, inputs, "high")
			if err != nil {
				t.Fatal(err)
			}
			record.TurnID = turn.ID

			waitErr := record.wait(ctx, r)
			record.Errors = signals.errors(thread.ID, turn.ID)
			captureErr := record.capture(account, entry, c.RequiredHeadings)
			path, saveErr := record.save(evidence)
			if saveErr != nil {
				t.Fatal(saveErr)
			}
			t.Logf("saved %s thread=%s turn=%s errors=%v correlated calls=%d", filepath.Base(path), record.ThreadStatus, record.TurnStatus, record.Errors, len(record.Reads))
			if waitErr != nil || captureErr != nil {
				t.Fatal("collect terminal evidence", waitErr, captureErr)
			}
			if os.Getenv("YIJIE_ACCOUNT_SKILL_EXHAUSTED_CONTROL") == "1" {
				if record.ThreadStatus != "systemError" || record.TurnStatus != "failed" {
					t.Fatal("expected exhausted-meter terminal")
				}
				for _, fact := range record.Errors {
					if fact.HTTPStatus == 429 && !fact.WillRetry {
						return
					}
				}
				t.Fatal("missing terminal local HTTP 429")
			}
			if !record.matched(c) {
				t.Fatal("native turn lacks correlated resource reads, requested headings, or a completed public answer")
			}
		})
	}
}
