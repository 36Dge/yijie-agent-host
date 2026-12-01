package app

import (
	"encoding/json"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"testing"
)

func TestPersonalScheduledCandidateUsesAccountDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("YIJIE_ENV", "local")
	t.Setenv("YIJIE_LOCAL_PROFILE", "")
	t.Setenv("YIJIE_LOGIN_PROFILE", "phone_sms")
	t.Setenv("YIJIE_PERSONAL_HOST_INSTANCE", uuid.NewString())
	for range 2 {
		owner, tenant := uuid.NewString(), uuid.NewString()
		base := filepath.Join(root, "accounts", owner, tenant)
		host, runtime := filepath.Join(base, "host"), filepath.Join(base, "runtime")
		work := filepath.Join(base, "chat", "scheduled-workspaces", tenant, owner)
		for _, dir := range []string{host, runtime, work} {
			if err = os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		encoded, err := json.Marshal(ScheduledCandidateConfig{SchemaVersion: 1, OwnerUserID: owner, TenantID: tenant, WorkspaceRoot: work})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(ScheduledCandidateEnvironment, string(encoded))
		got, err := loadScheduledCandidate(host, runtime, uuid.NewString(), os.Getppid())
		if err != nil || got == nil || got.WorkspaceRoot != work {
			t.Fatal("account scheduled workspace not selected", err)
		}
	}
}

func TestFEAT155DraftCandidateConfigIsNativeAndOrdinaryDefaultStaysOff(t *testing.T) {
	t.Setenv(ScheduledCandidateEnvironment, "")
	got, err := loadScheduledCandidate("", "", "", 0)
	if err != nil || got != nil {
		t.Fatal("ordinary profile changed", err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	owner, tenant, nonce := uuid.NewString(), uuid.NewString(), uuid.NewString()
	host, runtime, workspace := filepath.Join(root, "host"), filepath.Join(root, "runtime"), filepath.Join(root, "chat", "scheduled-workspaces", tenant, owner)
	for _, dir := range []string{host, runtime, workspace} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	value := ScheduledCandidateConfig{SchemaVersion: 1, OwnerUserID: owner, TenantID: tenant, WorkspaceRoot: workspace}
	bytes, _ := json.Marshal(value)
	t.Setenv(ScheduledCandidateEnvironment, string(bytes))
	t.Setenv("YIJIE_ENV", "local")
	t.Setenv("YIJIE_LOCAL_PROFILE", "demo_fast")
	got, err = loadScheduledCandidate(host, runtime, nonce, os.Getppid())
	if err != nil || got == nil || got.WorkspaceRoot != workspace {
		t.Fatal(got, err)
	}
	if _, err = loadScheduledCandidate(host, runtime, nonce, 0); err == nil {
		t.Fatal("unmanaged candidate accepted")
	}
	if _, err = loadScheduledCandidate(host, host, nonce, os.Getppid()); err == nil {
		t.Fatal("overlapping homes accepted")
	}
	value.OwnerUserID = uuid.NewString()
	bytes, _ = json.Marshal(value)
	t.Setenv(ScheduledCandidateEnvironment, string(bytes))
	if _, err = loadScheduledCandidate(host, runtime, nonce, os.Getppid()); err == nil {
		t.Fatal("scope mismatch accepted")
	}
}
