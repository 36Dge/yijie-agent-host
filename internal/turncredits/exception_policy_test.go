package turncredits

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
)

func TestM3InputTariffBoundaries(t *testing.T) {
	for _, row := range []struct {
		qty  int
		tier string
	}{{512000, "small"}, {512001, "large"}, {524288, "large"}, {524289, "large"}} {
		o := modelResponseObserver{provider: "minimax", request: modelRequest{Model: "MiniMax-M3"}}
		o.response([]byte(fmt.Sprintf(`{"id":"r","model":"MiniMax-M3","usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":0},"output_tokens":0}}`, row.qty)))
		if !o.complete || len(o.lines) == 0 || o.lines[0].Meter != "minimax.m3.standard."+row.tier+".input" {
			t.Fatalf("%d: %+v", row.qty, o.lines)
		}
	}
}

func isolatedRecorder(t *testing.T, home, history string) *Recorder {
	t.Helper()
	dsn, worker := os.Getenv("YIJIE_CREDIT_ISOLATED_DSN_FILE"), os.Getenv("YIJIE_CREDIT_TEST_WORKER")
	if dsn == "" || worker == "" {
		t.Skip("select isolated billing worker and schema")
	}
	r, err := StartWithHistory(home, worker, dsn, history, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestHostedSearchAndCommandPhysicalLink(t *testing.T) {
	r := isolatedRecorder(t, t.TempDir(), "")
	defer r.Close()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		model, provider, output string
		points                  int64
	}{
		{"MiniMax-M3", "minimax", "", 3},
		{"kimi-k3.1-pro", "kimi", `,"output":[{"type":"web_search_call","status":"completed"}]`, 20},
		{"kimi-k3.1-pro", "kimi", `,"output":[{"type":"web_search_call","id":"observed","status":"completed"},{"type":"web_search_call","status":"in_progress"},{"type":"web_search_call","id":"observed","status":"completed"}]`, 65},
	} {
		thread, turn, id := uuid.NewString(), uuid.NewString(), uuid.NewString()
		root := Root(thread, turn)
		check(r.Record(wire.CreditEvent{Kind: wire.Start, Turn: root}))
		raw := fmt.Sprintf(`{"id":"%s","object":"response","model":"%s","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0}%s}`, id, test.model, test.output)
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(raw))
		}))
		b, _ := json.Marshal(map[string]any{"model": test.model, "tools": []map[string]string{{"type": "web_search"}}, "client_metadata": map[string]string{"thread_id": thread, "turn_id": turn}})
		resp := httptest.NewRecorder()
		forwardModel(r, gateway.Client(), providerRoute{name: test.provider, base: gateway.URL}, "/responses", resp, httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(b)))
		gateway.Close()
		if resp.Code != 200 {
			t.Fatal(resp.Code)
		}
		// The native command returns the actual model response ID. Debit the
		// physical model once even though that same response is surfaced twice.
		for _, phase := range []string{"started", "completed", "completed"} {
			item, _ := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "item": map[string]string{"type": "commandExecution", "id": "native-wrapper", "status": "completed", "command": "python3 report.py", "aggregatedOutput": raw}})
			check(r.Native("item/"+phase, item))
		}
		check(r.Record(wire.CreditEvent{Kind: wire.Close, Turn: root}))
		view, err := r.View(context.Background(), root)
		check(err)
		if view.PointsHundredths == nil || *view.PointsHundredths != test.points {
			t.Fatalf("%s expected %d got %+v", test.provider, test.points, view)
		}
	}
}

func TestUpgradeImportsNativeIntervalsAndWaivesOldConflict(t *testing.T) {
	home, history := t.TempDir(), t.TempDir()
	r := isolatedRecorder(t, home, "")
	rootThread, childThread := uuid.NewString(), uuid.NewString()
	rootTurn, childTurn := uuid.NewString(), uuid.NewString()
	root, child := Root(rootThread, rootTurn), Root(childThread, childTurn)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	emit := func(kind wire.CreditEventKind, turn, op, receipt string, lines ...wire.CreditLine) {
		t.Helper()
		check(r.Record(wire.CreditEvent{Kind: kind, Turn: turn, Operation: op, Receipt: receipt, Version: legacyVersion, Lines: lines}))
	}
	emit(wire.Start, root, "", "")
	model := Hash("model", root)
	emit(wire.Open, root, model, "")
	emit(wire.Confirm, root, model, model, wire.CreditLine{Meter: "kimi.k31.input", Quantity: 1000})
	lost := Hash("old-disputed", root)
	emit(wire.Open, root, lost, "")
	emit(wire.Close, root, "", "")
	emit(wire.Start, child, "", "")
	op := Hash("tool", childThread, childTurn, "opaque")
	check(r.bind("pending-tool", op, "commandExecution"))
	emit(wire.Open, child, op, "")
	emit(wire.Close, child, "", "")
	check(r.Close())
	dir := filepath.Join(history, "sessions")
	check(os.MkdirAll(dir, 0700))
	write := func(thread, turn string, source any, start, end int) {
		t.Helper()
		lines := []any{map[string]any{"type": "session_meta", "payload": map[string]any{"id": thread, "source": source}},
			map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": turn, "started_at": start}},
			map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": turn, "completed_at": end}}}
		var body strings.Builder
		enc := json.NewEncoder(&body)
		for _, row := range lines {
			check(enc.Encode(row))
		}
		check(os.WriteFile(filepath.Join(dir, "rollout-"+thread+".jsonl"), []byte(body.String()), 0600))
	}
	write(rootThread, rootTurn, "cli", 100, 200)
	write(childThread, childTurn, map[string]any{"subagent": map[string]any{"thread_spawn": map[string]string{"parent_thread_id": rootThread}}}, 130, 150)
	for range 2 {
		r = isolatedRecorder(t, home, history)
		deadline := time.Now().Add(12 * time.Second)
		for {
			v, err := r.View(context.Background(), root)
			check(err)
			if v.PointsHundredths != nil && *v.PointsHundredths == 30 && v.BalanceHundredths == 999999970 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("historical 0.20 + 0.10, expected 0.30, got %+v", v)
			}
			time.Sleep(75 * time.Millisecond)
		}
		check(r.Close())
	}
}
