package skillmarket

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/skillmarketv2"
)

func TestFEAT174AccountCompleteBundledResourceInventory(t *testing.T) {
	steps := make(chan skillReadStep, 2)
	s, runtime, cfg := nativeServiceForProfile(t, true, skillReadProvider(t, steps))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ctx = codex.WithPermissionMode(codex.WithModelProfile(ctx, codex.KimiK31ProfileID), codex.PermissionFull)
	catalog, err := s.Catalog(ctx)
	if err != nil || len(catalog.Skills) != 38 {
		t.Fatal("unexpected release catalogue", err)
	}
	type check struct {
		Directory string
		Files     map[string]string
	}
	var checks []check
	fileCount := 0
	for _, skill := range catalog.Skills {
		mutate(t, s, skill.Id, wire.MutationKindInstall)
		var e entry
		if err = s.get("entries", skill.Id, &e); err != nil {
			t.Fatal(err)
		}
		state, err := s.readState(ctx, e)
		if err != nil || !state.EffectiveEnabled || len(state.Skills) != 1 || state.Skills[0].Path == nil || state.CacheVersion == nil || *state.CacheVersion != e.Selected.NativePackageVersion {
			t.Fatal("native installation or version unavailable", skill.Id, err)
		}
		files := make(map[string]string, len(e.Selected.Files))
		for _, file := range e.Selected.Files {
			files[file.Path] = file.Sha256
		}
		checks = append(checks, check{filepath.Dir(string(*state.Skills[0].Path)), files})
		fileCount += len(files)
	}
	account := filepath.Dir(cfg.HostHome)
	cwd := filepath.Join(account, "chat", "chat-workspaces", "tenant", "owner", "release inventory")
	if err = os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cwd, "release-files.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	thread, err := runtime.StartThread(ctx, cwd)
	if err != nil {
		t.Fatal(err)
	}
	// Only evaluate files declared by the real release, from paths returned
	// by plugin/state/read. No package is executed during the inventory.
	program := `import hashlib, json, os
from pathlib import Path
with open('release-files.json') as stream:
    checks = json.load(stream)
count = 0
for package in checks:
    root = Path(package['Directory'])
    if 'SKILL.md' not in os.listdir(root):
        raise ValueError('missing entrypoint')
    for name, expected in package['Files'].items():
        if hashlib.sha256((root / name).read_bytes()).hexdigest() != expected:
            raise ValueError('release digest mismatch for ' + name)
        count += 1
print('verified', len(checks), 'packages and', count, 'files')`
	steps <- func(_ []map[string]json.RawMessage) map[string]any {
		return readSkillCommand("inventory", "/usr/bin/python3 -B -c "+shellReadPath(program))
	}
	expected := fmt.Sprintf("verified %d packages and %d files", len(checks), fileCount)
	steps <- func(items []map[string]json.RawMessage) map[string]any {
		out := skillReadOutput(items, "inventory")
		if !strings.Contains(out, expected) {
			t.Errorf("release verification failed: %.400s", out)
		}
		return skillReadComplete()
	}
	msg, _ := codex.TextUserInput("Verify installed release resources against the published file digests.")
	turn, err := runtime.StartTurnV2(ctx, thread.ID, []codex.UserInput{msg}, "max")
	if err != nil {
		t.Fatal(err)
	}
	waitSkillReadTurn(t, ctx, runtime, thread.ID, turn.ID)
	t.Log(expected)
}
