package turncredits

import (
	"context"
	"sync"
	"testing"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
)

type collectedPersonalFacts struct {
	sync.Mutex
	events map[uuid.UUID]map[string]bool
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
	return nil
}

func TestPersonalDeliveryRestoresTheOriginalSend(t *testing.T) {
	ctx := context.Background()
	aHome, bHome := t.TempDir(), t.TempDir()
	sink := &collectedPersonalFacts{events: map[uuid.UUID]map[string]bool{}}
	newHost := func(home string) *Recorder {
		r, e := StartPersonal(home, sink, nil)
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
