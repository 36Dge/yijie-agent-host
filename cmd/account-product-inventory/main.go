// Read-only operator inventory for the original daily Skill installation.
package main

import (
	"fmt"
	"github.com/36Dge/yijie-agent-host/internal/skillmarket"
	"github.com/google/uuid"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 2 {
		os.Exit(2)
	}
	run, err := uuid.Parse(os.Args[1])
	if err != nil || run.String() != os.Args[1] || run == uuid.Nil {
		os.Exit(2)
	}
	repo, err := os.Getwd()
	if err != nil || filepath.Base(repo) != "yijie-agent-host" {
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		os.Exit(1)
	}
	dest := filepath.Join(home, "Library/Application Support/ai.yijie.feat178/environment/migrations", run.String())
	info, err := os.Lstat(dest)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		os.Exit(1)
	}
	if real, err := filepath.EvalSymlinks(dest); err != nil || real != dest {
		os.Exit(1)
	}
	data, err := skillmarket.TransferInventory(filepath.Join(filepath.Dir(repo), "yijie-desktop/.local/demo-fast/host-home"), filepath.Join(home, "Library/Application Support/com.yijie.ai/skill-market"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "Original Skill registry requires reconciliation")
		os.Exit(1)
	}
	if err = skillmarket.WriteTransferInventory(filepath.Join(dest, "skill-sources.json"), data); err != nil {
		os.Exit(1)
	}
	fmt.Printf("Verified %d Skill registry entries\n", len(data))
}
