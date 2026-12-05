package turncredits

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
)

func TestSupplierReceiptsDoNotDoubleCountCacheReasoningOrSearch(t *testing.T) {
	model := "kimi-k3.1-pro"
	o := modelResponseObserver{provider: "kimi", request: modelRequest{Model: model}, searches: map[string]bool{}}
	// The same hosted operation is present in the stream and terminal output.
	o.event([]byte(`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws1","status":"completed"}}`))
	o.event([]byte(`{"type":"response.completed","response":{"id":"resp1","model":"kimi-k3.1-pro","prompt_cache_options":{"ttl":"1h"},"output":[{"type":"web_search_call","id":"ws1"}],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":400,"cache_write_tokens":125},"output_tokens":120,"output_tokens_details":{"reasoning_tokens":20}}}}`))
	if !o.complete || o.invalid {
		t.Fatal("completed usage lost")
	}
	got := map[string]int64{}
	for _, line := range o.lines {
		got[line.Meter] += line.Quantity
	}
	for _, w := range []wire.CreditLine{{Meter: "kimi.k31.input", Quantity: 475}, {Meter: "kimi.k31.cached", Quantity: 400}, {Meter: "kimi.k31.write_1h", Quantity: 125}, {Meter: "kimi.k31.output", Quantity: 120}} {
		if got[w.Meter] != w.Quantity {
			t.Fatalf("%s = %d", w.Meter, got[w.Meter])
		}
	}
	if len(o.searches) != 1 || !o.searches["ws1"] {
		t.Fatal("wrong hosted search count", o.searches)
	}
	var receipt map[string]any
	_ = json.Unmarshal([]byte(`{"id":"r","model":"kimi-k3.1-pro","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":10},"output_tokens":12}}`), &receipt)
	b, _ := json.Marshal(receipt)
	o = modelResponseObserver{provider: "kimi", request: modelRequest{Model: model}, searches: map[string]bool{}}
	o.response(b)
	if o.complete {
		t.Fatal("unreported cache writes were charged")
	}
}
func TestModelRequestIdentity(t *testing.T) {
	const thread = "9bbb881d-46d9-4d88-9370-c2e826cf9628"
	const turn = "2154144d-5e4b-47af-9dcf-18f4e477cf8d"
	req := modelRequest{}
	req.Meta.Thread = thread
	req.Meta.Turn = turn
	if _, _, ok := requestIdentity(nil, req); !ok {
		t.Fatal("missing native binding")
	}
	req.Meta.Nested = `{"turn_id":"4f2950ec-c229-4bae-bc81-8d7a0e219eaf"}`
	if _, _, ok := requestIdentity(nil, req); ok {
		t.Fatal("conflicting binding")
	}
}

func TestMissingCacheBreakdownOnlySettlesWhenUnique(t *testing.T) {
	for _, row := range []struct {
		name, model, provider, usage string
		complete                     bool
	}{
		{"Kimi fully cached", "kimi-k3.1-pro", "kimi", `{"input_tokens":10,"input_tokens_details":{"cached_tokens":10},"output_tokens":2}`, true},
		{"Kimi all writes", "kimi-k3.1-pro", "kimi", `{"input_tokens":10,"input_tokens_details":{"cache_write_tokens":10},"output_tokens":2}`, true},
		{"Kimi missing nonzero split", "kimi-k3.1-pro", "kimi", `{"input_tokens":10,"input_tokens_details":{"cached_tokens":5},"output_tokens":2}`, false},
		{"MiniMax empty input", "MiniMax-M3", "minimax", `{"input_tokens":0,"output_tokens":2}`, true},
		{"MiniMax unknown cache", "MiniMax-M3", "minimax", `{"input_tokens":10,"output_tokens":2}`, false},
		{"MiniMax 512k boundary", "MiniMax-M3", "minimax", `{"input_tokens":517000,"input_tokens_details":{"cached_tokens":0},"output_tokens":2}`, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			o := modelResponseObserver{provider: row.provider, request: modelRequest{Model: row.model}}
			o.response([]byte(`{"id":"resp","model":"` + row.model + `","output":[],"usage":` + row.usage + `}`))
			if o.complete != row.complete {
				t.Fatalf("complete=%v", o.complete)
			}
		})
	}
}

// An ordinary gateway-status fixture contains no dispatch or usage evidence.
type gatewayResponseFixture struct{}

type recordedModelResponse struct {
	status int
	body   string
}

func (r recordedModelResponse) RoundTrip(*http.Request) (*http.Response, error) {
	contentType := "text/event-stream"
	if r.status != http.StatusOK {
		contentType = "text/plain"
	}
	return &http.Response{StatusCode: r.status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(r.body))}, nil
}

func TestPersonalObserverOnlyReportsAnInterruptedModelStream(t *testing.T) {
	const created = "data: {\"type\":\"response.created\"}\n\n"
	const receipt = `data: {"type":"response.completed","response":{"id":"receipt","model":"MiniMax-M3","output":[],"usage":{"input_tokens":0,"output_tokens":2}}}`
	for _, tc := range []struct {
		name   string
		status int
		stream string
		want   wire.CreditEventKind
	}{
		{"observed stream ended before a terminal", 200, created, wire.Waive},
		{"stream ended partway through an event", 200, created + "data: {\"type\":\"response.output_text.delta\",", wire.Waive},
		{"accepted SSE closed before its first event", 200, "", wire.Waive},
		{"receipt without trailing delimiter", 200, created + receipt, wire.Confirm},
		{"malformed delimited event", 200, created + "data: broken\n\n", ""},
		{"terminal without enough usage", 200, created + "data: {\"type\":\"response.completed\",\"response\":{}}", ""},
		{"explicit provider error", 200, created + "data: {\"type\":\"error\"}\n\n", ""},
		{"completion marker", 200, created + "data: [DONE]\n\n", ""},
		{"gateway status without a stream", 502, "model unavailable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &collectedPersonalFacts{events: map[uuid.UUID]map[string]bool{}}
			rec, err := StartPersonal(t.TempDir(), "", sink, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer rec.Close()
			thread, turn, send := uuid.New(), uuid.New(), uuid.New()
			if err := rec.BindPersonalTurn(context.Background(), send, thread, turn); err != nil {
				t.Fatal(err)
			}
			root := Root(thread.String(), turn.String())
			data, _ := json.Marshal(map[string]any{"model": "MiniMax-M3", "client_metadata": modelMeta{Thread: thread.String(), Turn: turn.String()}})
			req := httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(data))
			out := httptest.NewRecorder()
			forwardModel(rec, &http.Client{Transport: recordedModelResponse{tc.status, tc.stream}}, providerRoute{name: "minimax", base: "http://localhost"}, "/responses", out, req)
			if out.Code != tc.status || out.Body.String() != tc.stream {
				t.Fatal("forwarded stream changed")
			}
			if err := rec.Record(wire.CreditEvent{Kind: wire.Close, Turn: root}); err != nil {
				t.Fatal(err)
			}
			rec.mu.Lock()
			err = rec.flush()
			rec.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			sink.Lock()
			defer sink.Unlock()
			var opened string
			var resolved wire.CreditEventKind
			for _, fact := range sink.facts {
				if fact.Turn != root {
					t.Fatal("wrong turn")
				}
				if fact.Kind == wire.Open && fact.Basis != nil && *fact.Basis == "model.minimax" {
					opened = fact.Operation
				}
				if fact.Kind == wire.Waive && (fact.Operation != opened || fact.Basis == nil || *fact.Basis != "model_stream_disconnected") {
					t.Fatal("wrong disconnect attribution")
				}
				if fact.Operation == opened && (fact.Kind == wire.Waive || fact.Kind == wire.Confirm) {
					if resolved != "" {
						t.Fatal("physical request resolved twice")
					}
					resolved = fact.Kind
				}
			}
			if opened == "" || resolved != tc.want {
				t.Fatalf("physical request resolution %q, want %q", resolved, tc.want)
			}
		})
	}
}

func (gatewayResponseFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("model unavailable")), Request: req}, nil
}

func TestBareGatewayErrorStaysPending(t *testing.T) {
	dsn, worker := os.Getenv("YIJIE_CREDIT_ISOLATED_DSN_FILE"), os.Getenv("YIJIE_CREDIT_TEST_WORKER")
	if dsn == "" || worker == "" {
		t.Skip("select isolated local billing worker and schema")
	}
	rec, err := Start(t.TempDir(), worker, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	thread, turn := uuid.NewString(), uuid.NewString()
	root := Root(thread, turn)
	if err := rec.Record(wire.CreditEvent{Kind: wire.Start, Turn: root}); err != nil {
		t.Fatal(err)
	}
	reqBody, _ := json.Marshal(map[string]any{"model": "MiniMax-M3", "client_metadata": map[string]string{"thread_id": thread, "turn_id": turn}})
	req := httptest.NewRequest(http.MethodPost, "/responses", bytes.NewReader(reqBody))
	result := httptest.NewRecorder()
	forwardModel(rec, &http.Client{Transport: gatewayResponseFixture{}}, providerRoute{name: "minimax", base: "http://localhost"}, "/responses", result, req)
	if result.Code != http.StatusBadGateway {
		t.Fatal("expected stored gateway status", result.Code)
	}
	if err := rec.Record(wire.CreditEvent{Kind: wire.Close, Turn: root}); err != nil {
		t.Fatal(err)
	}
	v, err := rec.View(context.Background(), root)
	if err != nil || v.State != wire.Pending || v.PointsHundredths != nil || v.BalanceHundredths != 1_000_000_000 {
		t.Fatalf("gateway error without a receipt changed the ledger: %+v %v", v, err)
	}
}
