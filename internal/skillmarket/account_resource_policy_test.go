package skillmarket

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/skillmarketv2"
)

func TestFEAT174AccountSkillPermissionsFollowLifecycle(t *testing.T) {
	steps := make(chan skillReadStep, 2)
	s, runtime, cfg := nativeServiceForProfile(t, true, skillReadProvider(t, steps))
	account := filepath.Dir(cfg.HostHome)
	cwd := filepath.Join(account, "chat", "chat-workspaces", "tenant", "owner", "lifecycle")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ctx = codex.WithModelProfile(ctx, codex.KimiK31ProfileID)
	id := "yijie.sourcing-selection.sales-negotiator"
	mutate(t, s, id, wire.MutationKindInstall)
	var e entry
	if err := s.get("entries", id, &e); err != nil {
		t.Fatal(err)
	}
	state, err := s.readState(ctx, e)
	if err != nil || len(state.Skills) != 1 || state.Skills[0].Path == nil {
		t.Fatal("installed skill path", err)
	}
	marketDir := filepath.Dir(string(*state.Skills[0].Path))
	thread, err := runtime.StartThread(ctx, cwd)
	if err != nil {
		t.Fatal(err)
	}

	check := func(stage string, mode codex.PermissionMode, enabled bool) {
		t.Helper()
		list, err := runtime.ListSkills(ctx, []string{cwd}, true)
		if err != nil || len(list) != 1 {
			t.Fatal("list current skills", err)
		}
		allowed := map[string]bool{}
		var systemEntry string
		for _, sk := range list[0].Skills {
			if sk.Enabled && sk.Scope == codex.SkillScopeSystem {
				allowed[filepath.Dir(sk.Path)] = true
				if systemEntry == "" {
					systemEntry = sk.Path
				}
			}
		}
		if systemEntry == "" {
			t.Fatal("missing actual bundled system skill")
		}
		if enabled {
			allowed[marketDir] = true
		}
		bytes, err := os.ReadFile(systemEntry)
		if err != nil {
			t.Fatal(err)
		}
		steps <- func(_ []map[string]json.RawMessage) map[string]any {
			return readSkillCommand("system_read", "/usr/bin/shasum -a 256 "+shellReadPath(systemEntry))
		}
		steps <- func(items []map[string]json.RawMessage) map[string]any {
			if !strings.Contains(skillReadOutput(items, "system_read"), digest(bytes)) {
				t.Error("bundled system resource unavailable", stage)
			}
			return skillReadComplete()
		}
		msg, _ := codex.TextUserInput("Read the local system skill instructions.")
		turn, err := runtime.StartTurnV2(codex.WithPermissionMode(ctx, mode), thread.ID, []codex.UserInput{msg}, "max")
		if err != nil {
			t.Fatal(stage, err)
		}
		waitSkillReadTurn(t, ctx, runtime, thread.ID, turn.ID)
		assertAccountReadProfile(t, account, cwd, thread.ID, turn.ID, mode, allowed)
		t.Log(stage, mode, "verified exact skill read grants", len(allowed))
	}
	check("initial", codex.PermissionFull, true)
	mutate(t, s, id, wire.MutationKindDisable)
	check("disabled on loaded thread", codex.PermissionAuto, false)
	mutate(t, s, id, wire.MutationKindEnable)
	check("re-enabled on loaded thread", codex.PermissionAsk, true)
	files, err := readVerifiedFiles(filepath.Join(s.root(e.market()), e.Selected.SourcePath, "skills/main"), e.Selected)
	if err != nil {
		t.Fatal(err)
	}
	files["references/packing.md"] = []byte("Ordinary packaging guidance.\n")
	updated := e.Selected
	updated.ContentVersion = "1.0.1"
	updated = populateSource(updated, files)
	if err = materializeSource(s.root(e.market()), updated, files); err != nil {
		t.Fatal(err)
	}
	e.Offer = &updated
	if err = s.saveEntry(e); err != nil {
		t.Fatal(err)
	}
	mutate(t, s, id, wire.MutationKindRefresh)
	state, err = s.readState(ctx, e)
	if err != nil || len(state.Skills) != 1 || state.Skills[0].Path == nil {
		t.Fatal("refreshed installation", err)
	}
	nextDir := filepath.Dir(string(*state.Skills[0].Path))
	if nextDir == marketDir {
		t.Fatal("refresh did not switch native versions")
	}
	marketDir = nextDir
	check("refreshed exact version", codex.PermissionAuto, true)
	if err = runtime.Shutdown(ctx); err != nil {
		t.Fatal("normal shutdown", err)
	}
	options, _ := nativeTestConfigurations.Load(runtime)
	runtime = codex.NewManager(options.(codex.Config), nil)
	if err = runtime.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := runtime.Shutdown(ctx); err != nil {
			t.Error("normal shutdown", err)
		}
	}()
	s.config.Runtime = runtime
	if err = s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	s.MarkReady()
	s.updateSubmissionReadiness()
	if _, err = runtime.ResumeThread(ctx, thread.ID); err != nil {
		t.Fatal(err)
	}
	check("cold resume", codex.PermissionFull, true)
	mutate(t, s, id, wire.MutationKindUninstall)
	check("uninstalled", codex.PermissionAsk, false)
}

// Inspect the native turn's effective policy. Prove absence of foreign-account
// exceptions and writable package paths without opening private data or
// attempting to modify an installation.
func assertAccountReadProfile(t *testing.T, account, cwd, thread, turn string, mode codex.PermissionMode, wanted map[string]bool, privateFiles ...string) {
	t.Helper()
	rt := filepath.Join(account, "runtime")
	logs, err := filepath.Glob(filepath.Join(rt, "sessions", "*", "*", "*", "rollout-*-"+thread+".jsonl"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("expected one native rollout, got %d: %v", len(logs), err)
	}
	f, err := os.Open(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	for decoder.More() {
		var row struct {
			Type    string
			Payload json.RawMessage
		}
		if err = decoder.Decode(&row); err != nil {
			t.Fatal(err)
		}
		if row.Type != "turn_context" {
			continue
		}
		var p struct {
			TurnID            string `json:"turn_id"`
			PermissionProfile struct {
				Type, Network string
				FileSystem    struct {
					Type    string
					Entries []struct {
						Path struct {
							Type, Path string
							Value      struct{ Kind string }
						}
						Access string
					}
				} `json:"file_system"`
			} `json:"permission_profile"`
		}
		if err = json.Unmarshal(row.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.TurnID != turn {
			continue
		}
		profile := p.PermissionProfile
		wantNetwork := "restricted"
		if mode == codex.PermissionFull {
			wantNetwork = "enabled"
		}
		if profile.Type != "managed" || profile.FileSystem.Type != "restricted" || profile.Network != wantNetwork {
			t.Fatal("changed account enforcement", mode)
		}
		appRoot := filepath.Dir(filepath.Dir(filepath.Dir(account)))
		seen := map[string]bool{}
		denied := map[string]bool{}
		privateDenied, workWritable := false, false
		for _, entry := range profile.FileSystem.Entries {
			path := entry.Path.Path
			if entry.Access == "deny" {
				denied[path] = true
				if path == appRoot {
					privateDenied = true
				}
				continue
			}
			if path == appRoot || strings.HasPrefix(path, appRoot+string(os.PathSeparator)) {
				switch {
				case path == cwd && entry.Access == "write":
					workWritable = true
				case entry.Access == "read" && wanted[path]:
					seen[path] = true
				case entry.Access == "read" && (path == filepath.Join(rt, "memories") || filepath.Dir(path) == filepath.Join(rt, "tmp", "arg0")):
					// Existing native runtime helpers.
				default:
					t.Fatalf("unexpected account filesystem exception %s %s", entry.Access, path)
				}
			}
		}
		if !privateDenied || !workWritable || !reflect.DeepEqual(wanted, seen) {
			t.Fatalf("account deny=%t workspace write=%t skill grants %d of %d", privateDenied, workWritable, len(seen), len(wanted))
		}
		for _, path := range privateFiles {
			if !denied[path] {
				t.Fatal("missing private management file restriction", filepath.Base(path))
			}
		}
		return
	}
	t.Fatal("missing recorded turn permission profile")
}

func TestFEAT174AccountLocalAndCompatibleSkillPackages(t *testing.T) {
	steps := make(chan skillReadStep, 2)
	_, runtime, config := nativeServiceForProfile(t, true, skillReadProvider(t, steps))
	account := filepath.Dir(config.HostHome)
	cwd := filepath.Join(account, "chat", "chat-workspaces", "tenant", "owner", "compatibility")
	local := filepath.Join(account, "runtime", "skills", "packaging-guide")
	for _, dir := range []string{cwd, local, filepath.Join(account, "skills")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	note := ordinaryMarkdown("packaging-guide")
	localEntry := filepath.Join(local, "SKILL.md")
	if err := os.WriteFile(localEntry, note, 0600); err != nil {
		t.Fatal(err)
	}
	old, opts, items := ordinaryLegacyAt(t, runtime, filepath.Join(account, "skills", "installed"), 1)
	defer old.Close()
	legacyDir := filepath.Join(opts.ManagedRoot, items[0].ID)
	legacyEntry := filepath.Join(legacyDir, items[0].Entrypoint)
	body, err := os.ReadFile(legacyEntry)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ctx = codex.WithPermissionMode(codex.WithModelProfile(ctx, codex.KimiK31ProfileID), codex.PermissionFull)
	list, err := runtime.ListSkills(ctx, []string{cwd}, true)
	if err != nil || len(list) != 1 {
		t.Fatal("skill discovery", err)
	}
	allowed := map[string]bool{local: true, legacyDir: true}
	for _, sk := range list[0].Skills {
		if sk.Enabled && sk.Scope == codex.SkillScopeSystem {
			allowed[filepath.Dir(sk.Path)] = true
		}
	}
	thread, err := runtime.StartThread(ctx, cwd)
	if err != nil {
		t.Fatal(err)
	}
	steps <- func(_ []map[string]json.RawMessage) map[string]any {
		return readSkillCommand("read_packages", "/usr/bin/shasum -a 256 "+shellReadPath(localEntry)+" "+shellReadPath(legacyEntry))
	}
	steps <- func(items []map[string]json.RawMessage) map[string]any {
		got := skillReadOutput(items, "read_packages")
		if !strings.Contains(got, digest(note)) || !strings.Contains(got, digest(body)) {
			t.Errorf("local and compatibility package reads: %.240s", got)
		}
		return skillReadComplete()
	}
	msg, _ := codex.TextUserInput("Read the available local packaging and sourcing guidance.")
	turn, err := runtime.StartTurnV2(ctx, thread.ID, []codex.UserInput{msg}, "max")
	if err != nil {
		t.Fatal(err)
	}
	waitSkillReadTurn(t, ctx, runtime, thread.ID, turn.ID)
	assertAccountReadProfile(t, account, cwd, thread.ID, turn.ID, codex.PermissionFull, allowed, filepath.Join(legacyDir, ".yijie-install.json"), filepath.Join(legacyDir, ".yijie-disabled"))
}
