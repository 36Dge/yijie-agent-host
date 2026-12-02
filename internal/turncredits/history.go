package turncredits

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	bolt "go.etcd.io/bbolt"
)

type turnInterval struct {
	start, end           int64
	child, bound         bool
	thread, turn, parent string
}
type rolloutEnvelope struct {
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}
type rolloutMeta struct {
	ID     string          `json:"id"`
	Source json.RawMessage `json:"source"`
}
type lifecycle struct {
	Type    string   `json:"type"`
	Turn    string   `json:"turn_id"`
	Started *int64   `json:"started_at"`
	Ended   *int64   `json:"completed_at"`
	Call    string   `json:"call_id"`
	Status  string   `json:"status"`
	Command []string `json:"command"`
	Output  string   `json:"aggregated_output"`
}

func shellWrapper(command string) bool {
	switch command {
	case "/bin/sh", "/bin/zsh", "/bin/bash", "sh", "zsh", "bash":
		return true
	}
	return false
}

// Rollouts may contain large inline artifacts. Read past unrelated oversized
// records and retain only thread/turn identities and native lifecycle times.
func (r *Recorder) readIntervals(file io.Reader, intervals map[string]turnInterval) error {
	reader := bufio.NewReaderSize(file, 64<<10)
	var thread string
	var child bool
	var record []byte
	oversized := false
	for {
		part, err := reader.ReadSlice('\n')
		if !oversized {
			if len(record)+len(part) > 8<<20 {
				record = nil
				oversized = true
			} else {
				record = append(record, part...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && err != io.EOF {
			return err
		}
		if !oversized && (bytes.Contains(record, []byte(`"session_meta"`)) || bytes.Contains(record, []byte(`"event_msg"`))) {
			var env rolloutEnvelope
			if json.Unmarshal(record, &env) == nil {
				switch env.Type {
				case "session_meta":
					var meta rolloutMeta
					if json.Unmarshal(env.Payload, &meta) == nil && isID(meta.ID) {
						thread = meta.ID
						var src struct {
							Subagent json.RawMessage `json:"subagent"`
						}
						child = json.Unmarshal(meta.Source, &src) == nil && len(src.Subagent) > 0
						if r.binding("orphan-child", thread) != "" {
							child = true
						}
					}
				case "event_msg":
					var e lifecycle
					if thread != "" && json.Unmarshal(env.Payload, &e) == nil && isID(e.Turn) {
						if e.Type == "exec_command_end" && e.Call != "" {
							op := Hash("tool", thread, e.Turn, e.Call)
							if r.binding("pending-tool", op) == "commandExecution" {
								if e.Status == "declined" || len(e.Command) == 1 && knownLocalCommand(e.Command[0]) || len(e.Command) == 3 && (e.Command[1] == "-lc" || e.Command[1] == "-c") && shellWrapper(e.Command[0]) && knownLocalCommand(e.Command[2]) {
									if err := r.bind("old-command-zero", op, "1"); err != nil {
										return err
									}
								}
								if link := linkedPhysical(nil, e.Output, thread); link != "" {
									if err := r.bind("old-command-link", op, link); err != nil {
										return err
									}
								}
							}
							break
						}
						if e.Type != "task_started" && e.Type != "turn_started" && e.Type != "task_complete" && e.Type != "turn_complete" && e.Type != "turn_aborted" {
							break
						}
						key := Root(thread, e.Turn)
						v := intervals[key]
						parent := r.RootFor(thread, e.Turn)
						v.child, v.bound = child, child && parent != key
						if v.bound {
							v.thread, v.turn, v.parent = thread, e.Turn, parent
						}
						at := env.Timestamp.UnixMilli()
						switch e.Type {
						case "task_started", "turn_started":
							if e.Started != nil && *e.Started > 0 {
								at = *e.Started * 1000
							}
							if at > 0 && (v.start == 0 || at < v.start) {
								v.start = at
							}
						case "task_complete", "turn_complete", "turn_aborted":
							if e.Ended != nil && *e.Ended > 0 {
								at = *e.Ended * 1000
							}
							if at > v.end {
								v.end = at
							}
						default:
							break
						}
						if v.start > 0 || v.end > 0 {
							intervals[key] = v
						}
					}
				}
			}
		}
		record = record[:0]
		oversized = false
		if err == io.EOF {
			return nil
		}
	}
}

func (r *Recorder) scanIntervals(home string, selectFile func(string) bool) (map[string]turnInterval, error) {
	intervals := map[string]turnInterval{}
	for _, name := range []string{"sessions", "archived_sessions"} {
		dir := filepath.Join(home, name)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			select {
			case <-r.stop:
				return fs.SkipAll
			default:
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() || !strings.HasPrefix(d.Name(), "rollout-") || !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			if !selectFile(d.Name()) {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			return r.readIntervals(f, intervals)
		})
		if err != nil {
			return nil, err
		}
	}
	return intervals, nil
}

// Import once per policy version into the durable delivery queue. Root times are
// enqueued first. The worker updates only turns which already have billing facts.
func (r *Recorder) importIntervals(home string) error {
	if home == "" || r.binding("history-imported", Version) != "" {
		return nil
	}
	intervals, err := r.scanIntervals(home, func(string) bool { return true })
	if err != nil {
		return err
	}

	select {
	case <-r.stop:
		return nil
	default:
	}
	var roots, children []string
	for k, v := range intervals {
		if v.start <= 0 || v.end < v.start || v.bound {
			continue
		}
		if v.child {
			children = append(children, k)
		} else {
			roots = append(roots, k)
		}
	}
	sort.Strings(roots)
	sort.Strings(children)
	return r.save(func(tx *bolt.Tx) error {
		for _, k := range append(roots, children...) {
			v := intervals[k]
			kind := wire.HistoricalRoot
			if v.child {
				kind = wire.HistoricalChild
			}
			if err := enqueue(tx, wire.CreditEvent{Kind: kind, Turn: k, AtMs: &v.start, UntilMs: &v.end, Version: Version}); err != nil {
				return err
			}
		}
		return tx.Bucket(bindings).Put([]byte(Hash("history-imported", Version)), []byte("1"))
	})
}
