//go:build ignore

// One audited, local-only FEAT-177 repair. Run from the Agent Host root with
// "go run scripts/feat177-reconcile-local-zero.go check|apply". The original
// daily Host must exit normally before apply can acquire its delivery store.
// This tool is not included in the Host binary and accepts no target or amount.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	credits "github.com/36Dge/yijie-agent-host/internal/turncredits"
	"github.com/google/uuid"
)

const proofSHA256 = "c0a1b5f85be449a727806142df6b6a0479ad9785b3dd23bed0fa1d4b2c8cbf25"

type proof struct {
	Kind      string `json:"kind"`
	Scope     string `json:"demo_scope"`
	Root      string `json:"root_turn"`
	Operation string `json:"operation"`
	Version   string `json:"tariff_version"`
	Native    struct {
		Thread   string `json:"thread"`
		Turn     string `json:"turn"`
		Coverage string `json:"coverage_operation"`
	} `json:"native"`
	Verifier struct {
		Witness string `json:"witness_sha256"`
	} `json:"local_verifier"`
}

func verifiedBytes(path, digest string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(b)
	if hex.EncodeToString(h[:]) != digest {
		return nil, errors.New("evidence digest differs")
	}
	return b, nil
}

// Read-only precondition and replay check. The standard Recorder and its API
// worker below exclusively own receipt insertion, settlement and posting.
func status(ctx context.Context, p proof) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "yijie-postgres", "psql", "-XqAt", "-U", "yijie", "-d", "yijie_api", "-v", "ON_ERROR_STOP=1",
		"-v", "ns="+p.Scope, "-v", "turn="+p.Root, "-v", "op="+p.Operation, "-v", "coverage="+p.Native.Coverage, "-v", "tariff="+p.Version, "-v", "receipt="+proofSHA256)
	cmd.Stdin = strings.NewReader(`BEGIN READ ONLY;
SELECT CASE
 WHEN t.points IS NULL AND op.receipt IS NULL AND post.posting_key IS NULL AND proof.id IS NULL THEN 'pending'
 WHEN t.points=0 AND op.receipt=:'receipt' AND proof.operation=op.id
      AND proof.quantities='[]'::jsonb AND post.delta=0 THEN 'settled'
 ELSE 'conflict' END
FROM public.demo_credit_turns t
JOIN public.demo_credit_operations op ON (op.scope,op.turn_id)=(t.scope,t.id) AND op.id=:'op' AND op.tariff=:'tariff'
JOIN public.demo_credit_operations cov ON (cov.scope,cov.turn_id)=(t.scope,t.id) AND cov.id=:'coverage' AND cov.receipt=cov.id
JOIN public.demo_credit_receipts cover ON cover.scope=cov.scope AND cover.id=cov.receipt AND cover.operation=cov.id AND cover.quantities='[]'::jsonb
LEFT JOIN public.demo_credit_receipts proof ON proof.scope=t.scope AND proof.id=:'receipt'
LEFT JOIN public.demo_credit_postings post ON post.scope=t.scope AND post.posting_key=t.id::text
WHERE t.scope=:'ns' AND t.id=:'turn' AND t.started AND t.closed
 AND NOT EXISTS (SELECT 1 FROM public.demo_credit_operations extra WHERE (extra.scope,extra.turn_id)=(t.scope,t.id) AND extra.id NOT IN (op.id,cov.id))
 AND NOT EXISTS (SELECT 1 FROM public.demo_credit_receipts other WHERE other.scope=t.scope AND
       ((other.operation=op.id AND other.id<>:'receipt') OR (other.operation=cov.id AND other.id<>cov.id)))
 AND NOT EXISTS (SELECT 1 FROM public.demo_credit_lines l WHERE l.scope=t.scope AND l.receipt IN (:'receipt',cov.receipt));
COMMIT;
`)
	raw, err := cmd.Output()
	if err != nil {
		return "", errors.New("could not verify the local ledger")
	}
	state := strings.TrimSpace(string(raw))
	if state != "pending" && state != "settled" {
		return "", errors.New("original operation, coverage or prior receipt differs")
	}
	return state, nil
}

func run() error {
	if len(os.Args) != 2 || (os.Args[1] != "check" && os.Args[1] != "apply") {
		return errors.New("choose check or apply")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if filepath.Base(cwd) != "yijie-agent-host" {
		return errors.New("run from the Agent Host module root")
	}
	root := filepath.Dir(cwd)
	home := filepath.Join(root, "yijie-desktop/.local/demo-fast/host-home")
	b, err := verifiedBytes(filepath.Join(root, "yijie/docs/features/FEAT-177-local-demo-turn-credits/evidence/local-validation-zero-receipt.json"), proofSHA256)
	if err != nil {
		return err
	}
	var p proof
	if err = json.Unmarshal(b, &p); err != nil {
		return err
	}
	if _, err = verifiedBytes(filepath.Join(root, ".local/feat177-acceptance/enabled-audit/resumed-local-no-dispatch.json"), p.Verifier.Witness); err != nil {
		return err
	}
	scope := uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-local-demo/"+home))
	if p.Kind != "model_local_validation_not_dispatched" || scope.String() != p.Scope || credits.Root(p.Native.Thread, p.Native.Turn) != p.Root || credits.Hash("model-coverage", p.Native.Thread, p.Native.Turn) != p.Native.Coverage {
		return errors.New("local billing identity differs")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	state, err := status(ctx, p)
	if err != nil {
		return err
	}
	if os.Args[1] == "check" {
		fmt.Println(state)
		return nil
	}
	if _, err = os.Stat(filepath.Join(home, "turn-credit-delivery.db")); err != nil {
		return err
	}
	rec, err := credits.Start(home, filepath.Join(root, "yijie-desktop/.local/development/bin/yijie-turn-credits"), filepath.Join(root, "yijie-infra/environments/local/generated/builtin-web/postgres-dsn"))
	if err != nil {
		return err
	}
	defer rec.Close()
	before, err := rec.View(ctx, p.Root)
	if err != nil {
		return err
	}
	state, err = status(ctx, p)
	if err != nil {
		return err
	}
	if string(before.State) != state || rec.RootFor(p.Native.Thread, p.Native.Turn) != p.Root {
		return errors.New("Host and ledger correlation differ")
	}
	if err = rec.Confirm(p.Root, p.Operation, proofSHA256, nil); err != nil {
		return err
	}
	after, err := rec.View(ctx, p.Root)
	if err != nil {
		return err
	}
	expectedRevision := before.Revision
	if state == "pending" {
		expectedRevision++
	}
	if after.PointsHundredths == nil || *after.PointsHundredths != 0 || after.BalanceHundredths != before.BalanceHundredths || after.Revision != expectedRevision {
		return errors.New("original settlement could not be verified")
	}
	now, err := status(ctx, p)
	if err != nil || now != "settled" {
		return errors.New("linked zero receipt missing after confirmation")
	}
	return json.NewEncoder(os.Stdout).Encode(after)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
