package codex

import (
	"encoding/json"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

const personalPermissionProfile = "yijie-personal"

func personalThreadConfig(config map[string]any) map[string]any {
	if config == nil {
		config = make(map[string]any)
	}
	config["permissions"] = map[string]any{personalPermissionProfile: map[string]any{
		"filesystem": map[string]any{":minimal": "read", ":workspace_roots": "read"},
		"network":    map[string]any{"enabled": false},
	}}
	return config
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
	operator, e := user.Current()
	if e != nil {
		return denied
	}
	for _, dir := range []string{filepath.Dir(filepath.Dir(filepath.Dir(base))), filepath.Dir(os.Getenv("YIJIE_PERSONAL_HOME")),
		filepath.Dir(os.Getenv("YIJIE_MINIMAX_API_KEY_FILE")), filepath.Join(operator.HomeDir, "Library", "Keychains")} {
		if !filepath.IsAbs(dir) || containsPath(dir, cwd) || containsPath(cwd, dir) {
			return denied
		}
	}
	return nil
}
func (m *Manager) checkPersonalThread(response threadResponse) error {
	if !m.config.PersonalAccount {
		return nil
	}
	var legacy struct {
		Type    string `json:"type"`
		Network bool   `json:"networkAccess"`
	}
	if response.ActiveProfile == nil || response.ActiveProfile.ID != personalPermissionProfile || response.ActiveProfile.Extends != nil ||
		response.ApprovalPolicy != "never" || json.Unmarshal(response.Sandbox, &legacy) != nil || legacy.Type != "readOnly" || legacy.Network {
		return errors.New("personal Runtime permission profile unavailable")
	}
	return m.checkPersonalProject(response.Thread.Cwd)
}
