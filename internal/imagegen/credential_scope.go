package imagegen

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

func legacyArkAccount(home string) string {
	digest := sha256.Sum256([]byte(home))
	return hex.EncodeToString(digest[:])
}

// PlatformArkCredential selects only an item in the fixed Seedream Keychain service.
// A legacy standalone Host can still use its own provisioned item. An account
// Host must receive the installation selector from its native launcher.
func PlatformArkCredential(account, home string, personal, attended bool) (func(context.Context) (string, error), error) {
	if account == "" && !personal {
		account = legacyArkAccount(home)
	}
	decoded, err := hex.DecodeString(account)
	if err != nil || len(decoded) != sha256.Size || account != strings.ToLower(account) {
		return nil, errors.New("platform media Keychain account is not configured")
	}
	return readArkCredential(account, attended), nil
}
