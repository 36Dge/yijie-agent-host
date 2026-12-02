// Package turncredits durably forwards content-free execution facts to the
// local API worker. The worker alone prices and posts charges.
package turncredits

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

const Version = "cny-2026-11-29"
const legacyVersion = "cny-2026-11-28"

var queue = []byte("events")
var bindings = []byte("thread-bindings")
var review = []byte("review")
var pendingChildren = []byte("pending-bound-children")
var unavailable = errors.New("credit ledger unavailable")

type Recorder struct {
	personal                   PersonalSink
	db                         *bolt.DB
	workerPath, dsnFile, scope string
	wake                       chan struct{}
	stop                       chan struct{}
	done                       chan struct{}
	mu                         sync.Mutex
	cmd                        *exec.Cmd
	input                      io.WriteCloser
	output                     *json.Decoder
}

func Hash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
func Root(thread, turn string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-credit-turn-v1/"+thread+"/"+turn)).String()
}
func Start(home, worker, dsn string) (*Recorder, error) {
	return StartWithHistory(home, worker, dsn, "", nil)
}
func StartWithHistory(home, worker, dsn, codexHome string, sourcesReady <-chan struct{}) (*Recorder, error) {
	return startRecorder(home, worker, dsn, codexHome, sourcesReady, nil)
}

func startRecorder(home, worker, dsn, codexHome string, sourcesReady <-chan struct{}, personal PersonalSink) (*Recorder, error) {
	db, err := bolt.Open(filepath.Join(home, "turn-credit-delivery.db"), 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{queue, bindings, review, pendingChildren} {
			if _, e := tx.CreateBucketIfNotExists(name); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	r := &Recorder{db: db, personal: personal, workerPath: worker, dsnFile: dsn, scope: uuid.NewSHA1(uuid.NameSpaceOID, []byte("yijie-local-demo/"+home)).String(), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	go r.run(codexHome, sourcesReady)
	return r, nil
}
func (r *Recorder) run(codexHome string, sourcesReady <-chan struct{}) {
	defer close(r.done)
	r.mu.Lock()
	if r.personal == nil {
		_, _ = r.request(wire.CreditRequest{Query: &wire.CreditQuery{}})
	}
	r.mu.Unlock()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	ready := sourcesReady == nil
	historyDone := r.personal != nil
	marketScanDone := r.personal != nil
	var marketCursor string
	nextReview := time.Now()
	var nextChildren time.Time
	for {
		select {
		case <-r.stop:
			return
		case <-r.wake:
		case <-tick.C:
		}
		r.mu.Lock()
		if !ready {
			select {
			case <-sourcesReady:
				ready = true
			default:
			}
		}
		if ready && codexHome != "" && !time.Now().Before(nextChildren) {
			_ = r.recoverBoundChildren(codexHome)
			nextChildren = time.Now().Add(15 * time.Second)
		}
		if ready && !historyDone {
			historyDone = r.importIntervals(codexHome) == nil
		}
		if err := r.flush(); err == nil && historyDone && !marketScanDone {
			marketCursor, marketScanDone = r.reconcileLegacyMarket(marketCursor)
		}
		if !time.Now().Before(nextReview) {
			r.retryReview()
			nextReview = time.Now().Add(time.Minute)
		}
		r.mu.Unlock()
	}
}
func (r *Recorder) Close() error {
	close(r.stop)
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = r.flush()
	r.closeWorker()
	return r.db.Close()
}
func (r *Recorder) closeWorker() {
	if r.cmd == nil {
		return
	}
	_ = r.input.Close()
	_ = r.cmd.Wait()
	r.cmd = nil
}
func (r *Recorder) request(req wire.CreditRequest) (wire.CreditReply, error) {
	var reply wire.CreditReply
	if r.personal != nil {
		return r.personalRequest(req)
	}
	if r.cmd == nil {
		cmd := exec.Command(r.workerPath)
		cmd.Env = []string{"YIJIE_ENV=local", "YIJIE_LOCAL_PROFILE=demo_fast", "YIJIE_CREDIT_SCOPE=" + r.scope, "YIJIE_CREDIT_DSN_FILE=" + r.dsnFile}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return reply, unavailable
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			stdin.Close()
			return reply, unavailable
		}
		if err = cmd.Start(); err != nil {
			stdin.Close()
			stdout.Close()
			return reply, unavailable
		}
		r.cmd, r.input, r.output = cmd, stdin, json.NewDecoder(stdout)
	}
	if err := json.NewEncoder(r.input).Encode(req); err != nil {
		r.closeWorker()
		return reply, unavailable
	}
	if err := r.output.Decode(&reply); err != nil {
		r.closeWorker()
		return reply, unavailable
	}
	if !reply.Ok && (reply.Review == nil || !*reply.Review) {
		return reply, unavailable
	}
	return reply, nil
}
func enqueue(tx *bolt.Tx, e wire.CreditEvent) error {
	if e.Lines == nil {
		e.Lines = []wire.CreditLine{}
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	q := tx.Bucket(queue)
	n, err := q.NextSequence()
	if err != nil {
		return err
	}
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], n)
	return q.Put(k[:], b)
}

func (r *Recorder) save(write func(*bolt.Tx) error) error {
	if err := r.db.Update(write); err != nil {
		return err
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return nil
}

func (r *Recorder) Record(e wire.CreditEvent) error {
	return r.save(func(tx *bolt.Tx) error { return enqueue(tx, e) })
}

func (r *Recorder) Open(root, operation string) error {
	return r.Record(wire.CreditEvent{Turn: root, Kind: wire.Open, Operation: operation, Version: Version})
}

// The single submitting worker can report no dispatch even when its local
// admission acknowledgement is late. A terminal marker prevents that older
// admission from opening a new hold. Neither path resubmits the request.
func (r *Recorder) WebDispatch(key, id, thread, turn string) error {
	op := "web:" + id
	ownerKey := []byte(Hash("web-dispatch", key))
	closedKey := []byte(Hash("web-undispatched", key))
	root := ""
	if thread != "" {
		root = r.RootFor(thread, turn)
	}
	return r.save(func(tx *bolt.Tx) error {
		b := tx.Bucket(bindings)
		owner := string(b.Get(ownerKey))
		closed := b.Get(closedKey) != nil
		if thread == "" {
			if closed {
				return nil
			}
			if err := b.Put(closedKey, []byte{1}); err != nil {
				return err
			}
			if owner == "" {
				return nil
			}
			// The API can independently observe the same zero on its web ledger.
			// Both observations must produce the identical immutable receipt key.
			hash := sha256.Sum256([]byte("kimi-rest/" + id))
			return enqueue(tx, wire.CreditEvent{Kind: wire.Confirm, Turn: owner, Operation: op, Receipt: hex.EncodeToString(hash[:]), Version: Version})
		}
		if closed || (owner != "" && owner != root) {
			return errors.New("web operation closed or bound to another turn")
		}
		if owner != "" {
			return nil
		}
		if err := b.Put(ownerKey, []byte(root)); err != nil {
			return err
		}
		return enqueue(tx, wire.CreditEvent{Kind: wire.Open, Turn: root, Operation: op, Version: Version})
	})
}

func (r *Recorder) Confirm(root, operation, receipt string, lines []wire.CreditLine) error {
	return r.Record(wire.CreditEvent{Turn: root, Kind: wire.Confirm, Operation: operation, Receipt: receipt, Version: Version, Lines: lines})
}
func (r *Recorder) flush() error {
	for {
		var key []byte
		var event wire.CreditEvent
		err := r.db.View(func(tx *bolt.Tx) error {
			k, v := tx.Bucket(queue).Cursor().First()
			if k == nil {
				return nil
			}
			key = append(key, k...)
			return json.Unmarshal(v, &event)
		})
		if err != nil || key == nil {
			return err
		}
		held := r.binding("review", event.Turn) != ""
		if !held {
			reply, e := r.deliver(event)
			if e != nil {
				return e
			}
			held = reply.Review != nil && *reply.Review
		}
		if err = r.db.Update(func(tx *bolt.Tx) error {
			q := tx.Bucket(queue)
			if held {
				if e := tx.Bucket(bindings).Put([]byte(Hash("review", event.Turn)), []byte("1")); e != nil {
					return e
				}
				if e := tx.Bucket(review).Put(key, q.Get(key)); e != nil {
					return e
				}
			}
			return q.Delete(key)
		}); err != nil {
			return err
		}
	}
}
func (r *Recorder) View(ctx context.Context, root string) (wire.CreditView, error) {
	if err := ctx.Err(); err != nil {
		return wire.CreditView{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.flush(); err != nil {
		return wire.CreditView{}, err
	}
	reply, err := r.request(wire.CreditRequest{Query: &wire.CreditQuery{Turn: root}})
	if err != nil || reply.View == nil {
		return wire.CreditView{}, unavailable
	}
	if root != "" && r.binding("review", root) != "" {
		reply.View.State = wire.Pending
		reply.View.PointsHundredths = nil
	}
	return *reply.View, nil
}

// Only opaque hashes are retained. Native IDs and message content are not copied.
func (r *Recorder) binding(kind, id string) string {
	var value string
	_ = r.db.View(func(tx *bolt.Tx) error { value = string(tx.Bucket(bindings).Get([]byte(Hash(kind, id)))); return nil })
	return value
}
func (r *Recorder) bind(kind, id, value string) error {
	return r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bindings).Put([]byte(Hash(kind, id)), []byte(value)) })
}
func (r *Recorder) RootFor(thread, turn string) string {
	if root := r.binding("turn", thread+"/"+turn); root != "" {
		return root
	}
	if root := r.binding("child", thread); root != "" {
		return root
	}
	return Root(thread, turn)
}
func (r *Recorder) BindChild(thread, root string) error { return r.bind("child", thread, root) }
func WorkerPath() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(p), "yijie-turn-credits"), nil
}

// Retry deferred work by turn after a worker restart or a historical tariff has
// been filled in. A disputed turn never blocks unrelated accounts/turns.
func (r *Recorder) retryReview() {
	type saved struct {
		key   []byte
		event wire.CreditEvent
	}
	var items []saved
	if err := r.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(review).ForEach(func(k, v []byte) error {
			var e wire.CreditEvent
			if err := json.Unmarshal(v, &e); err != nil {
				return err
			}
			items = append(items, saved{append([]byte(nil), k...), e})
			return nil
		})
	}); err != nil {
		return
	}
	blocked := map[string]bool{}
	touched := map[string]bool{}
	for _, item := range items {
		turn := item.event.Turn
		touched[turn] = true
		if blocked[turn] {
			continue
		}
		reply, err := r.deliver(item.event)
		if err != nil {
			return
		}
		if !reply.Ok && item.event.Version == legacyVersion && item.event.Operation != "" {
			// A replay can refer to an operation owned by another turn. Never
			// waive that owner's charge. Retire only this rejected old event.
			waiver := wire.CreditEvent{Kind: wire.Waive, Turn: turn, Operation: item.event.Operation, Version: Version, Basis: strptr("conflicting_evidence")}
			settled, err := r.request(wire.CreditRequest{Event: &waiver})
			if err != nil {
				return
			}
			if settled.Ok || (settled.Review != nil && *settled.Review) {
				if err = r.bind("retired-conflict", Hash(turn, item.event.Operation, item.event.Receipt), "1"); err != nil {
					return
				}
				reply.Ok = true
			}
		}
		if !reply.Ok {
			blocked[turn] = true
			continue
		}
		if err = r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(review).Delete(item.key) }); err != nil {
			return
		}
	}
	if len(touched) > 0 {
		_ = r.db.Update(func(tx *bolt.Tx) error {
			for turn := range touched {
				if !blocked[turn] {
					if err := tx.Bucket(bindings).Delete([]byte(Hash("review", turn))); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
}
