package turncredits

import (
	"errors"
	"strings"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	bolt "go.etcd.io/bbolt"
)

// The child marker has no price. Model, media and other supplier operations
// keep their own original receipts. Completion never estimates their cost.
func (r *Recorder) boundChild(root, thread, turn string, completed bool) error {
	if !isID(root) || !isID(thread) || !isID(turn) || root == Root(thread, turn) {
		return unavailable
	}
	op := Hash("child", thread, turn)
	return r.save(func(tx *bolt.Tx) error {
		b, pending := tx.Bucket(bindings), tx.Bucket(pendingChildren)
		doneKey := []byte(Hash("completed-bound-child", op))
		if prior := b.Get(doneKey); prior != nil {
			if string(prior) != root {
				return errors.New("child billing parent changed")
			}
			return nil
		}
		binding := thread + "/" + root
		if stored := pending.Get([]byte(op)); stored != nil && string(stored) != binding {
			return errors.New("child billing parent changed")
		} else if stored == nil {
			if err := enqueue(tx, wire.CreditEvent{Kind: wire.Open, Turn: root, Operation: op, Version: Version}); err != nil {
				return err
			}
			if err := pending.Put([]byte(op), []byte(binding)); err != nil {
				return err
			}
		}
		if !completed {
			return nil
		}
		if err := enqueue(tx, wire.CreditEvent{Kind: wire.Confirm, Turn: root, Operation: op, Receipt: op, Version: Version}); err != nil {
			return err
		}
		if err := pending.Delete([]byte(op)); err != nil {
			return err
		}
		return b.Put(doneKey, []byte(root))
	})
}

// Some native reviewers run without a foreground subscription. Recover their
// actual terminal facts from the same Runtime home that supplied the original
// parent binding. Older installations get one scan. Later scans open only
// rollouts for a child whose completion is outstanding.
func (r *Recorder) recoverBoundChildren(home string) error {
	const migration = "bound-child-terminals-v1"
	all := r.binding("history-imported", migration) == ""
	threads := map[string]bool{}
	if !all {
		if err := r.db.View(func(tx *bolt.Tx) error {
			return tx.Bucket(pendingChildren).ForEach(func(_, v []byte) error {
				thread, _, ok := strings.Cut(string(v), "/")
				if !ok || !isID(thread) {
					return unavailable
				}
				threads[thread] = true
				return nil
			})
		}); err != nil {
			return err
		}
		if len(threads) == 0 {
			return nil
		}
	}
	intervals, err := r.scanIntervals(home, func(name string) bool {
		suffix := strings.TrimSuffix(name, ".jsonl")
		return all || len(suffix) >= 36 && threads[suffix[len(suffix)-36:]]
	})
	if err != nil {
		return err
	}
	select {
	case <-r.stop:
		return nil
	default:
	}
	for _, v := range intervals {
		if !v.bound || v.start <= 0 || !isID(v.parent) || r.RootFor(v.thread, v.turn) != v.parent {
			continue
		}
		if err := r.boundChild(v.parent, v.thread, v.turn, v.end >= v.start); err != nil {
			return err
		}
	}
	if all {
		return r.bind("history-imported", migration, "1")
	}
	return nil
}
