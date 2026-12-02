package turncredits

import (
	"context"
	"encoding/json"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

type PersonalSink interface {
	Confirm(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error
	PostCredit(context.Context, uuid.UUID, wire.CreditEvent) error
}

type personalBinding struct{ Send, Thread, Turn uuid.UUID }

func StartPersonal(home, runtimeHome string, sink PersonalSink, ready <-chan struct{}) (*Recorder, error) {
	if sink == nil {
		return nil, unavailable
	}
	return startRecorder(home, "", "", runtimeHome, ready, sink)
}

// Persist the association before confirming to the server. A delayed fact or
// lost response uses this original send after reopening the account Host.
func (r *Recorder) BindPersonalTurn(ctx context.Context, send, thread, turn uuid.UUID) error {
	if r.personal == nil || send == uuid.Nil || thread == uuid.Nil || turn == uuid.Nil {
		return unavailable
	}
	value := personalBinding{send, thread, turn}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	key := []byte(Hash("personal-send", Root(thread.String(), turn.String())))
	if err = r.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bindings)
		if prior := b.Get(key); prior != nil && string(prior) != string(data) {
			return unavailable
		}
		return b.Put(key, data)
	}); err != nil {
		return err
	}
	return r.personal.Confirm(ctx, send, thread, turn)
}

func (r *Recorder) personalRequest(req wire.CreditRequest) (wire.CreditReply, error) {
	if req.Event == nil {
		return wire.CreditReply{}, unavailable
	}
	e := *req.Event
	raw := r.binding("personal-send", e.Turn)
	if raw == "" {
		// Early native events may precede the turn/start reply. Use the
		// existing durable per-root review queue until its binding arrives.
		hold := true
		return wire.CreditReply{Review: &hold}, nil
	}
	var binding personalBinding
	if err := json.Unmarshal([]byte(raw), &binding); err != nil {
		return wire.CreditReply{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if err := r.personal.Confirm(ctx, binding.Send, binding.Thread, binding.Turn); err != nil {
		return wire.CreditReply{}, err
	}
	if err := r.personal.PostCredit(ctx, binding.Send, e); err != nil {
		return wire.CreditReply{}, err
	}
	return wire.CreditReply{Ok: true}, nil
}
