package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/36Dge/yijie-agent-host/internal/turncredits"
)

func TestConcurrentMessageSettlesOneModelRequestAfterReopen(t *testing.T) {
	dsn, worker := os.Getenv("YIJIE_CREDIT_ISOLATED_DSN_FILE"), os.Getenv("YIJIE_CREDIT_TEST_WORKER")
	if dsn == "" || worker == "" {
		t.Skip("requires an isolated credit schema and billing worker")
	}
	home := filepath.Join(t.TempDir(), "host")
	runtime := &multimodalTestRuntime{}
	open := func() (*Service, *turncredits.Recorder, func()) {
		t.Helper()
		store, err := OpenStore(home)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := turncredits.Start(home, worker, dsn)
		if err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		closeHome := sync.OnceFunc(func() {
			if err := rec.Close(); err != nil {
				t.Error(err)
			}
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(closeHome)
		return NewService(runtime, store, NewEventHub(16, 8), nil, WithTurnCredits(rec)), rec, closeHome
	}
	service, rec, closeHome := open()
	reserveBoundSession(t, service.store)
	ctx := context.Background()
	before, err := service.ReadCredits(ctx, "", "")
	if err != nil || before.BalanceHundredths != 1_000_000_000 || before.Revision != 1 {
		t.Fatalf("fresh wallet: %+v %v", before, err)
	}

	// The production observer accepts only this verification upstream. Own
	// the listener before enabling it; an occupied port must never be used.
	listener, err := net.Listen("tcp4", "127.0.0.1:18083")
	if err != nil {
		t.Fatalf("acquire local model verification listener: %v", err)
	}
	var requests atomic.Int32
	peer := &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body struct {
			Model string
			Meta  map[string]string `json:"client_metadata"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&body) != nil ||
			body.Model != "kimi-k3.1-pro" || body.Meta["thread_id"] != testThreadID || body.Meta["turn_id"] != testTurnID {
			http.Error(w, "unexpected model request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"local-response","object":"response","status":"completed","model":"kimi-k3.1-pro","output":[],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0}}`)
	})}
	go func() { _ = peer.Serve(listener) }()
	t.Cleanup(func() {
		if err := peer.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	observer, err := turncredits.StartModelObserver(rec, "", "local-model-test", "http://"+listener.Addr().String()+"/v1")
	if err != nil {
		t.Fatal(err)
	}
	closeObserver := sync.OnceFunc(func() {
		if err := observer.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(closeObserver)
	input := StartTurnV2Input{AgentSessionID: testSessionID, OperationID: testTurnOperationID, ContentBlocks: []TurnContentBlock{{Type: ContentBlockText, Text: "An ordinary message."}}}
	modelRequest := fmt.Sprintf(`{"model":"kimi-k3.1-pro","client_metadata":{"thread_id":%q,"turn_id":%q}}`, testThreadID, testTurnID)
	accepted := checkConcurrentTurnReplay(t, service, runtime, input, func() (codex.TurnInfo, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, observer.BaseURL+"/kimi/v1/responses", strings.NewReader(modelRequest))
		if err != nil {
			return codex.TurnInfo{}, err
		}
		req.Header.Set("Authorization", "Bearer local-model-test")
		req.Header.Set("Content-Type", "application/json")
		res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			return codex.TurnInfo{}, err
		}
		defer res.Body.Close()
		if _, err = io.Copy(io.Discard, res.Body); err != nil {
			return codex.TurnInfo{}, err
		}
		if res.StatusCode != http.StatusOK {
			return codex.TurnInfo{}, fmt.Errorf("local model status %d", res.StatusCode)
		}
		return codex.TurnInfo{ID: testTurnID, Status: "inProgress"}, nil
	})
	for _, phase := range []struct{ method, status string }{
		{RuntimeNotificationTurnStarted, "inProgress"}, {RuntimeNotificationTurnCompleted, "completed"},
	} {
		service.HandleNotification(phase.method, rawJSON(t, map[string]any{"threadId": testThreadID, "turn": map[string]any{"id": accepted.ID, "status": phase.status}}))
	}
	verify := func(s *Service) {
		t.Helper()
		view, err := s.ReadCredits(ctx, testThreadID, accepted.ID)
		if err != nil || view.State != wire.Settled || view.PointsHundredths == nil || *view.PointsHundredths != 20 ||
			view.BalanceHundredths != before.BalanceHundredths-20 || view.Revision != before.Revision+1 || requests.Load() != 1 {
			t.Fatalf("model HTTP=%d, turn/wallet=%+v, err=%v", requests.Load(), view, err)
		}
	}
	verify(service)
	closeObserver()
	closeHome()
	reopened, _, _ := open()
	replay, err := reopened.StartTurnV2(ctx, input)
	if err != nil || replay.ID != accepted.ID {
		t.Fatalf("reopened replay: %+v %v", replay, err)
	}
	verify(reopened)
	t.Log("1 Runtime start, 1 local model POST, 0.20 points, balance 9999999.80 at revision 2 before and after reopen")
}
