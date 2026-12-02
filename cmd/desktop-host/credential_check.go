package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/36Dge/yijie-agent-host/internal/imagegen"
)

// Operator-only local diagnostic, using the real Host executable identity.
// No Runtime, provider HTTP, database, key write or unlock. Only an explicitly
// invoked attended authorize action requests system UI; check never does.
// A separate test executable cannot qualify the Host's Keychain access rights.
func checkMediaCredential(authorize bool) int {
	home := os.Getenv("YIJIE_AGENT_HOST_HOME")
	canonical, err := filepath.EvalSymlinks(home)
	info, statErr := os.Stat(home)
	personal := os.Getenv("YIJIE_LOGIN_PROFILE") == "phone_sms" && os.Getenv("YIJIE_LOCAL_PROFILE") == ""
	if os.Getenv("YIJIE_ENV") != "local" || (!personal && os.Getenv("YIJIE_LOCAL_PROFILE") != "demo_fast") || !filepath.IsAbs(home) || err != nil || canonical != home || statErr != nil || !info.IsDir() {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ready": false, "code": "invalid_local_scope"})
		return 2
	}
	if authorize {
		input, err := os.Stdin.Stat()
		if err != nil || input.Mode()&os.ModeCharDevice == 0 {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ready": false, "code": "attended_operator_required"})
			return 2
		}
	}
	lookup, err := imagegen.PlatformArkCredential(os.Getenv("YIJIE_ARK_KEYCHAIN_ACCOUNT"), home, personal, authorize)
	if err != nil {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ready": false, "code": "invalid_media_scope", "provider_requests": 0})
		return 2
	}
	key, err := lookup(context.Background())
	ready := err == nil && key != "" && strings.TrimSpace(key) == key && !strings.ContainsAny(key, "\x00\r\n")
	key = ""
	code := "credential_unavailable"
	if ready {
		code = "ready"
	}
	result := map[string]any{"ready": ready, "code": code, "provider_requests": 0}
	if !ready {
		var failure *imagegen.ProviderError
		if errors.As(err, &failure) && failure.CredentialReason != "" {
			result["reason"] = failure.CredentialReason
			if failure.KeychainStatus != 0 {
				result["keychain_status"] = failure.KeychainStatus
			}
		} else if err == nil {
			result["reason"] = "invalid_value"
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(result)
	if !ready {
		return 1
	}
	return 0
}
