package codex

import (
	"context"
	"testing"
)

func TestPersonalAskKeepsAccountThreadPermissions(t *testing.T) {
	manager := &Manager{config: Config{PersonalAccount: true, RuntimePermissionsEnabled: true}}
	if err := manager.ValidatePermissionMode(PermissionAsk); err != nil {
		t.Fatal(err)
	}
	ctx := WithPermissionMode(context.Background(), PermissionAsk)
	turn, err := manager.turnPermissions(ctx)
	if err != nil || turn.ApprovalPolicy != nil || turn.SandboxPolicy != nil {
		t.Fatal("scheduled turn changed the fixed thread policy", err)
	}
	policy, sandbox, reviewer, err := manager.threadPermissions(ctx)
	if err != nil || policy != nil || sandbox != nil || reviewer != nil {
		t.Fatal("an account thread requested a different sandbox", err)
	}
	for _, mode := range []PermissionMode{PermissionAuto, PermissionFull} {
		if err := manager.ValidatePermissionMode(mode); err != nil {
			t.Fatal("account workspace mode rejected", err)
		}
		turn, e := manager.turnPermissions(WithPermissionMode(context.Background(), mode))
		if e != nil || turn.SandboxPolicy != nil || turn.ApprovalPolicy == nil {
			t.Fatal("personal mode widened or omitted the named policy", e)
		}
	}
}
