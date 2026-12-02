package turncredits

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
)

type collectedPersonalFacts struct {
	sync.Mutex
	events map[uuid.UUID]map[string]bool
	facts  []wire.CreditEvent
}

func (c *collectedPersonalFacts) Confirm(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error {
	return nil
}
func (c *collectedPersonalFacts) PostCredit(_ context.Context, send uuid.UUID, e wire.CreditEvent) error {
	c.Lock()
	defer c.Unlock()
	if c.events[send] == nil {
		c.events[send] = map[string]bool{}
	}
	c.events[send][e.Turn] = true
	c.facts = append(c.facts, e)
	return nil
}

func TestPersonalDeliveryRestoresTheOriginalSend(t *testing.T) {
	ctx := context.Background()
	aHome, bHome := t.TempDir(), t.TempDir()
	sink := &collectedPersonalFacts{events: map[uuid.UUID]map[string]bool{}}
	newHost := func(home string) *Recorder {
		r, e := StartPersonal(home, "", sink, nil)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	a, b := newHost(aHome), newHost(bHome)
	thread, turn, send := uuid.New(), uuid.New(), uuid.New()
	first := wire.CreditEvent{Turn: Root(thread.String(), turn.String()), Kind: wire.Start, Version: Version}
	if e := a.Record(first); e != nil {
		t.Fatal(e)
	}
	if e := a.Close(); e != nil {
		t.Fatal(e)
	}
	otherThread, otherTurn, otherSend := uuid.New(), uuid.New(), uuid.New()
	if e := b.BindPersonalTurn(ctx, otherSend, otherThread, otherTurn); e != nil {
		t.Fatal(e)
	}
	if e := b.Record(wire.CreditEvent{Turn: Root(otherThread.String(), otherTurn.String()), Kind: wire.Start, Version: Version}); e != nil {
		t.Fatal(e)
	}
	if e := b.Close(); e != nil {
		t.Fatal(e)
	}
	a = newHost(aHome)
	if e := a.BindPersonalTurn(ctx, send, thread, turn); e != nil {
		t.Fatal(e)
	}
	a.mu.Lock()
	a.retryReview()
	a.mu.Unlock()
	if e := a.Close(); e != nil {
		t.Fatal(e)
	}
	if len(sink.events) != 2 || len(sink.events[send]) != 1 || !sink.events[send][first.Turn] ||
		len(sink.events[otherSend]) != 1 || sink.events[otherSend][first.Turn] {
		t.Fatal("account delivery bindings changed")
	}
}

func TestPersonalBoundReviewerCompletionUsesOriginalTerminal(t *testing.T) {
	home, history := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(history, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	parent, turn, send := uuid.New(), uuid.New(), uuid.New()
	child, childTurn := uuid.NewString(), uuid.NewString()
	root := Root(parent.String(), turn.String())
	op := Hash("child", child, childTurn)
	sink := &collectedPersonalFacts{events: map[uuid.UUID]map[string]bool{}}
	r, err := StartPersonal(home, "", sink, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err = r.BindPersonalTurn(context.Background(), send, parent, turn); err != nil {
		t.Fatal(err)
	}
	if err = r.bind("turn", child+"/"+childTurn, root); err != nil {
		t.Fatal(err)
	}
	// Old Hosts opened the child marker, but may not have observed completion.
	if err = r.Open(root, op); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(history, "sessions", "rollout-recovery-"+child+".jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write := func(kind string, payload any) {
		t.Helper()
		if err := json.NewEncoder(f).Encode(map[string]any{"timestamp": time.Now().UTC(), "type": kind, "payload": payload}); err != nil {
			t.Fatal(err)
		}
	}
	write("session_meta", map[string]any{"id": child, "source": map[string]any{"subagent": "review"}})
	write("event_msg", map[string]any{"type": "task_started", "turn_id": childTurn})
	recover := func() {
		t.Helper()
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := r.recoverBoundChildren(history); err != nil {
			t.Fatal(err)
		}
		if err := r.flush(); err != nil {
			t.Fatal(err)
		}
	}
	recover()
	if r.binding("completed-bound-child", op) != "" {
		t.Fatal("unfinished child was closed")
	}
	write("event_msg", map[string]any{"type": "task_complete", "turn_id": childTurn})
	recover()
	recover()
	if r.binding("completed-bound-child", op) != root {
		t.Fatal("missing original parent")
	}
	sink.Lock()
	defer sink.Unlock()
	count := 0
	for _, fact := range sink.facts {
		if fact.Kind == wire.Confirm && fact.Operation == op {
			if fact.Turn != root || fact.Receipt != op || len(fact.Lines) != 0 {
				t.Fatal("unexpected child fee")
			}
			count++
		}
	}
	if count != 1 {
		t.Fatal("terminal receipt count", count)
	}
}
