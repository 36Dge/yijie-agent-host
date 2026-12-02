//go:build !darwin || !cgo

package imagegen

import "context"

func readArkCredential(string, bool) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		return "", &ProviderError{Code: ErrorAuthentication, CredentialReason: "unsupported_platform"}
	}
}

func ArkCredential(home string) func(context.Context) (string, error) {
	return readArkCredential(legacyArkAccount(home), false)
}

// Operator authorization uses the same unsupported-platform result.
func OperatorArkCredential(home string) func(context.Context) (string, error) {
	return ArkCredential(home)
}
