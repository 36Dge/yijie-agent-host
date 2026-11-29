package turncredits

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

func TestLegacyConnectorSources(t *testing.T) {
	for _, label := range []string{"new-service/new_tool", "tushareMcp/tushare_daily", "mcpToolCall/another-provider/tool", "kimi-web/kimi_web_fetch"} {
		if !legacyMarketSource(label) {
			t.Errorf("unrecognized connector %q", label)
		}
	}
	for _, label := range []string{"", "dynamicToolCall/custom", "commandExecution", "imageGeneration", "web:operation"} {
		if legacyMarketSource(label) {
			t.Errorf("unproven source exempted %q", label)
		}
	}
}

func TestConnectorWrappersNeverWriteCreditFacts(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "facts.db"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bindings, queue} {
			if _, e := tx.CreateBucket(name); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rec := &Recorder{db: db}
	thread, turn := uuid.NewString(), uuid.NewString()
	for _, server := range []string{"yijie_market", "newly-installed-connector", "yijie_web", "yijie_media"} {
		for _, method := range []string{"item/started", "item/completed"} {
			event, _ := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "item": map[string]string{"id": "call", "type": "mcpToolCall", "server": server, "tool": "unlisted"}})
			if err := rec.Native(method, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.View(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bindings, queue} {
			if tx.Bucket(name).Stats().KeyN != 0 {
				t.Fatalf("connector wrapper persisted an entry in %s", name)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The caller supplies the normal worker and a disposable schema. No vendor is contacted.
func TestConnectorSettlementAndUpgrade(t *testing.T) {
	dsn, worker := os.Getenv("YIJIE_CREDIT_ISOLATED_DSN_FILE"), os.Getenv("YIJIE_CREDIT_TEST_WORKER")
	if dsn == "" || worker == "" {
		t.Skip("select isolated local billing worker and schema")
	}
	home := t.TempDir()
	start := func() *Recorder {
		t.Helper()
		r, e := Start(home, worker, dsn)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	rec := start()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	defer func() {
		if rec != nil {
			check(rec.Close())
		}
	}()
	thread, turn := uuid.NewString(), uuid.NewString()
	root := Root(thread, turn)
	emit := func(method string, item any) {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "turn": map[string]string{"id": turn}, "item": item})
		check(rec.Native(method, data))
	}
	emit("turn/started", nil)
	coverage := Hash("model-coverage", thread, turn)
	check(rec.Confirm(root, coverage, coverage, nil))
	for _, server := range []string{"yijie_market", "future_user_connector", "yijie_web", "yijie_media"} {
		item := map[string]string{"type": "mcpToolCall", "id": uuid.NewString(), "server": server, "tool": "ordinary_tool"}
		emit("item/started", item)
		emit("item/completed", item)
	}
	emit("item/started", map[string]any{"type": "commandExecution", "id": "pwd"})
	emit("item/completed", map[string]any{"type": "commandExecution", "id": "pwd", "commandActions": []map[string]string{{"type": "unknown", "command": "pwd"}}})
	for meter, qty := range map[string]int64{"kimi.k31.input": 1000, "kimi.web.pro": 1, "ark.seedream5.output.small": 1} {
		op := Hash(meter)
		check(rec.Open(root, op))
		check(rec.Confirm(root, op, op, []wire.CreditLine{{Meter: meter, Quantity: qty}}))
	}
	emit("turn/completed", nil)
	view := func(root string) wire.CreditView {
		t.Helper()
		v, e := rec.View(context.Background(), root)
		check(e)
		return v
	}
	checkPoints := func(r string, points, balance int64) {
		t.Helper()
		v := view(r)
		if v.State != wire.Settled || v.PointsHundredths == nil || *v.PointsHundredths != points || v.BalanceHundredths != balance {
			t.Fatal("incorrect settlement", v)
		}
	}
	// 0.20 model + 0.23 Pro + 4.50 image, zero across all connectors.
	checkPoints(root, 493, 999999507)
	legacy, legacyOp, ownedOp := uuid.NewString(), Hash("prior-market"), Hash("prior-owned")
	check(rec.Record(wire.CreditEvent{Turn: legacy, Kind: wire.Start}))
	check(rec.Open(legacy, legacyOp))
	check(rec.Open(legacy, ownedOp))
	check(rec.Record(wire.CreditEvent{Turn: legacy, Kind: wire.Close}))
	if view(legacy).State != wire.Pending {
		t.Fatal("expected original pending operation")
	}
	// Prior versions retained the source separately from the API worker.
	check(rec.bind("pending-tool", legacyOp, "future_market_service/unlisted_tool"))
	check(rec.Close())
	rec = nil
	rec = start()
	if view(legacy).State != wire.Pending {
		t.Fatal("market recovery waived owned operation")
	}
	check(rec.Confirm(legacy, ownedOp, ownedOp, []wire.CreditLine{{Meter: "kimi.web.basic", Quantity: 1}}))
	// Use the same restart/ticker path as the installed Host, without manually
	// invoking reconciliation or resubmitting any connector request.
	deadline := time.Now().Add(12 * time.Second)
	for view(legacy).State != wire.Settled && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	checkPoints(legacy, 15, 999999492)
	check(rec.Open(legacy, legacyOp)) // Replay a prior-version queued dispatch after restart.
	checkPoints(legacy, 15, 999999492)
	zero := uuid.NewString()
	oldOnly := Hash("old-only")
	check(rec.bind("pending-tool", oldOnly, "any_connector/any_tool"))
	check(rec.Record(wire.CreditEvent{Kind: wire.Start, Turn: zero}))
	check(rec.Open(zero, oldOnly))
	check(rec.Record(wire.CreditEvent{Kind: wire.Close, Turn: zero}))
	checkPoints(zero, 0, 999999492)
	// Replayed product and pre-dispatch observations of the same free search
	// settle once. A late admission cannot undo a known unsubmitted operation.
	webID, webTurn := uuid.NewString(), uuid.NewString()
	webRoot := Root(thread, webTurn)
	check(rec.Record(wire.CreditEvent{Kind: wire.Start, Turn: webRoot}))
	webKey := Hash("private-web-binding", webID)
	check(rec.WebDispatch(webKey, webID, thread, webTurn))
	check(rec.Confirm(webRoot, "web:"+webID, fmt.Sprintf("%x", sha256.Sum256([]byte("kimi-rest/"+webID))), nil))
	check(rec.WebDispatch(webKey, webID, "", ""))
	check(rec.WebDispatch(webKey, webID, "", ""))
	check(rec.Record(wire.CreditEvent{Kind: wire.Close, Turn: webRoot}))
	checkPoints(webRoot, 0, 999999492)
	unsent := uuid.NewString()
	check(rec.WebDispatch(unsent, unsent, "", ""))
	if err := rec.WebDispatch(unsent, unsent, thread, webTurn); err == nil {
		t.Fatal("reopened cancelled web admission")
	}
	t.Logf("mixed %.2f, recovered %.2f, connector-only 0.00, final balance %.2f", 4.93, 0.15, float64(view("").BalanceHundredths)/100)
}
