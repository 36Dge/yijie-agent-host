package turncredits

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
)

func TestKnownLocalCommand(t *testing.T) {
	for _, tc := range []struct {
		command string
		local   bool
	}{
		{`python -c "print('hello')"`, true},
		{`python3 -I -B -c 'total = 6*7; print("合计", total)'`, true},
		{`/bin/zsh -lc 'python3 -c "print(42)"'`, true},
		{`python3 -c 'print('\''hello'\'')'`, true},
		{"python3 - <<'DATA'\na=3+4\nprint('a;b',a)\nDATA\n", true},
		{"/bin/pwd -P", true},
		{`python3 report.py`, false},
		{`python3 -c "print(summary)"`, false},
		{`python3 -c 'print(render_summary())'`, false},
		{`python3 -c "print('$label')"`, false},
		{`python3 -c 'print(42)'; date`, false},
		{"python3 - <<'DATA'\nprint(42)\nDATA\ndate\n", false},
		{"python3 - <<DATA\nprint(42)\nDATA", false},
		{"", false},
	} {
		if got := knownLocalCommand(tc.command); got != tc.local {
			t.Errorf("local(%q)=%t, want %t", tc.command, got, tc.local)
		}
	}
}

// Each case has the same small-image receipt. Only the local proof differs.
// Supply the normal billing worker and a disposable local PostgreSQL schema.
func TestLocalScriptWithImage(t *testing.T) {
	dsn, worker := os.Getenv("YIJIE_CREDIT_ISOLATED_DSN_FILE"), os.Getenv("YIJIE_CREDIT_TEST_WORKER")
	if dsn == "" || worker == "" {
		t.Skip("select isolated local billing worker and schema")
	}
	rec, err := Start(t.TempDir(), worker, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	const literal = `python -c "print('hello')"`
	const wrapped = `/bin/zsh -lc 'python -c "print(42)"'`
	const opaque = "python3 report.py"
	var balance int64 = 1_000_000_000
	for _, tc := range []struct {
		name, startRaw, startAction, endRaw, endAction string
		local                                          bool
	}{
		{"reported literal", literal, literal, literal, literal, true},
		{"late details", "", "", wrapped, `python -c "print(42)"`, true},
		{"unknown file", opaque, opaque, opaque, opaque, false},
		{"inconsistent original", opaque, opaque, literal, literal, false},
		{"inconsistent summarized original", "", opaque, literal, literal, false},
		{"full invocation remains opaque", "", "", opaque, literal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			thread, turn := uuid.NewString(), uuid.NewString()
			root := Root(thread, turn)
			check := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			emit := func(method string, item any) {
				t.Helper()
				b, e := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "turn": map[string]string{"id": turn}, "item": item})
				check(e)
				check(rec.Native(method, b))
			}
			command := func(status, raw, action string) any {
				it := map[string]any{"id": "script", "type": "commandExecution", "status": status}
				if raw != "" {
					it["command"] = raw
				}
				if action != "" {
					it["commandActions"] = []nativeCommandAction{{Type: "unknown", Command: action}}
				}
				return it
			}
			emit("turn/started", nil)
			coverage := Hash("model-coverage", thread, turn)
			check(rec.Confirm(root, coverage, coverage, nil))
			emit("item/started", command("inProgress", tc.startRaw, tc.startAction))
			img := Hash("seedream", turn)
			check(rec.Open(root, img))
			check(rec.Confirm(root, img, Hash("ark-image", turn), []wire.CreditLine{{Meter: "ark.seedream5.output.small", Quantity: 1}}))
			emit("item/completed", command("completed", tc.endRaw, tc.endAction))
			emit("turn/completed", nil)
			points := int64(450)
			if !tc.local {
				points += 10
			}
			balance -= points
			for range 2 {
				v, e := rec.View(context.Background(), root)
				check(e)
				if v.BalanceHundredths != balance || v.State != wire.Settled || v.PointsHundredths == nil || *v.PointsHundredths != points {
					t.Fatalf("want %d hundredths and balance %d, got %+v", points, balance, v)
				}
				emit("item/completed", command("completed", tc.endRaw, tc.endAction))
			}
		})
	}
}
