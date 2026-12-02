package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/pelletier/go-toml/v2"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// Both identities use permissionPolicy. Named profiles add exclusions for
// application-owned resources when several accounts share one OS login.
func scopedProfile(mode PermissionMode) string {
	if mode == PermissionFull {
		return "yijie-local-full"
	}
	return "yijie-local-workspace"
}

func (m *Manager) privateResourceRoots() ([]string, error) {
	base := filepath.Dir(m.config.CodexHome)
	operator, err := user.Current()
	if err != nil {
		return nil, errors.New("personal resource scope unavailable")
	}
	roots := []string{filepath.Dir(filepath.Dir(filepath.Dir(base))),
		filepath.Dir(os.Getenv("YIJIE_PERSONAL_HOME")), filepath.Dir(os.Getenv("YIJIE_MINIMAX_API_KEY_FILE")),
		filepath.Join(operator.HomeDir, "Library", "Keychains")}
	if key := os.Getenv("YIJIE_KIMI_API_KEY_FILE"); key != "" {
		roots = append(roots, filepath.Dir(key))
	}
	if value := os.Getenv("YIJIE_PLATFORM_PRIVATE_ROOTS"); value != "" {
		var platform []string
		if len(value) > 16<<10 || json.Unmarshal([]byte(value), &platform) != nil || len(platform) > 32 {
			return nil, errors.New("invalid platform resource roots")
		}
		roots = append(roots, platform...)
	}
	for _, root := range roots {
		if strings.ContainsAny(root, "\x00\r\n*?[") || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
			return nil, errors.New("personal resource scope unavailable")
		}
	}
	return roots, nil
}

// turn/start resolves a profile from process config, not the overrides of
// thread/start. Install both once so changing mode on a loaded thread works.
func (m *Manager) scopedPermissionArguments() ([]string, error) {
	roots, err := m.privateResourceRoots()
	if err != nil {
		return nil, err
	}
	profiles := make(map[string]any)
	for _, mode := range []PermissionMode{PermissionAsk, PermissionFull} {
		fs := map[string]string{":workspace_roots": "write"}
		profile := map[string]any{"filesystem": fs}
		if mode == PermissionFull {
			fs[":root"] = "write"
			profile["network"] = map[string]bool{"enabled": true}
		} else {
			profile["extends"] = ":workspace"
		}
		for _, root := range roots {
			fs[root] = "deny"
		}
		profiles[scopedProfile(mode)] = profile
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).SetTablesInline(true).Encode(map[string]any{"permissions": profiles}); err != nil {
		return nil, err
	}
	return []string{"-c", strings.TrimSpace(buf.String()), "-c", "default_permissions=" + scopedProfile(PermissionAsk)}, nil
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
func (m *Manager) checkPersonalProject(path string) error {
	if !m.config.PersonalAccount {
		return nil
	}
	denied := errors.New("personal workspace location unavailable")
	cwd, e := filepath.EvalSymlinks(path)
	if e != nil || cwd != path {
		return denied
	}
	base := filepath.Dir(m.config.CodexHome)
	tenant, owner := filepath.Base(base), filepath.Base(filepath.Dir(base))
	managed := filepath.Join(base, "chat", "chat-workspaces", tenant, owner)
	scheduled := filepath.Join(base, "chat", "scheduled-workspaces", tenant, owner)
	if (containsPath(managed, cwd) && cwd != managed) || (containsPath(scheduled, cwd) && cwd != scheduled) {
		return nil
	}
	roots, e := m.privateResourceRoots()
	if e != nil {
		return denied
	}
	for _, dir := range roots {
		if containsPath(dir, cwd) || containsPath(cwd, dir) {
			return denied
		}
	}
	return nil
}
func (m *Manager) checkScopedThread(ctx context.Context, response threadResponse) error {
	if !m.config.PersonalAccount {
		return nil
	}
	mode, _ := m.executionMode(ctx)
	approval, reviewer, _, err := permissionPolicy(mode)
	var sandbox struct {
		Type    string `json:"type"`
		Network bool   `json:"networkAccess"`
	}
	// Runtime reports the restricted full profile as workspaceWrite with an
	// additional writable OS root. Its native profile also enforces deny paths.
	if err != nil || response.ActiveProfile == nil || response.ActiveProfile.ID != scopedProfile(mode) ||
		response.ApprovalPolicy != approval || response.ApprovalsReviewer != reviewer ||
		json.Unmarshal(response.Sandbox, &sandbox) != nil || sandbox.Type != "workspaceWrite" || sandbox.Network != (mode == PermissionFull) {
		return errors.New("scoped Runtime permission profile unavailable")
	}
	return m.checkPersonalProject(response.Thread.Cwd)
}
