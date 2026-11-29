package turncredits

import (
	"encoding/json"
	"strings"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	bolt "go.etcd.io/bbolt"
)

// Observe only identity, lifecycle and tool classification. Usage notifications
// are deliberately excluded: their cumulative values are replayable.
func (r *Recorder) Related(method string, data json.RawMessage) error {
	switch method {
	case "thread/started":
		return r.Native(method, data)
	case "turn/started", "turn/completed", "item/started", "item/completed":
	default:
		return nil
	}
	var n struct {
		Thread string `json:"threadId"`
		Turn   struct {
			ID string `json:"id"`
		} `json:"turn"`
		TurnID string `json:"turnId"`
	}
	if json.Unmarshal(data, &n) != nil {
		return nil
	}
	turn := n.TurnID
	if n.Turn.ID != "" {
		turn = n.Turn.ID
	}
	if r.RootFor(n.Thread, turn) == Root(n.Thread, turn) && r.binding("orphan-child", n.Thread) == "" {
		return nil
	}
	return r.Native(method, data)
}
func (r *Recorder) Native(method string, data json.RawMessage) error {
	switch method {
	case "thread/started", "turn/started", "turn/completed", "item/started", "item/completed":
	default:
		return nil
	}
	var n struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Thread   struct {
			ID     string `json:"id"`
			Parent string `json:"parentThreadId"`
		} `json:"thread"`
		Turn struct {
			ID      string `json:"id"`
			Started *int64 `json:"startedAt"`
			Ended   *int64 `json:"completedAt"`
		} `json:"turn"`
		Item struct {
			Output         string                `json:"aggregatedOutput"`
			Result         json.RawMessage       `json:"result"`
			Type           string                `json:"type"`
			ID             string                `json:"id"`
			Server         string                `json:"server"`
			Tool           string                `json:"tool"`
			Status         string                `json:"status"`
			Command        string                `json:"command"`
			CommandActions []nativeCommandAction `json:"commandActions"`
			Receivers      []string              `json:"receiverThreadIds"`
		} `json:"item"`
	}
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	if method == "thread/started" {
		if isID(n.Thread.ID) && isID(n.Thread.Parent) {
			if root := r.binding("active", n.Thread.Parent); root != "" {
				return r.BindChild(n.Thread.ID, root)
			}
			return r.bind("orphan-child", n.Thread.ID, "1")
		}
		return nil
	}
	turn := n.TurnID
	if n.Turn.ID != "" {
		turn = n.Turn.ID
	}
	if !isID(turn) || !isID(n.ThreadID) {
		return nil
	}
	root := r.RootFor(n.ThreadID, turn)
	switch method {
	case "turn/started":
		if err := r.bind("turn", n.ThreadID+"/"+turn, root); err != nil {
			return err
		}
		if err := r.bind("active", n.ThreadID, root); err != nil {
			return err
		}
		if root != Root(n.ThreadID, turn) {
			return r.Open(root, Hash("child", n.ThreadID, turn))
		}
		if err := r.Open(root, Hash("model-coverage", n.ThreadID, turn)); err != nil {
			return err
		}
		kind := wire.Start
		if r.binding("orphan-child", n.ThreadID) != "" {
			kind = wire.ChildStart
		}
		at := nativeTime(n.Turn.Started, turn, true)
		return r.Record(wire.CreditEvent{Kind: kind, Turn: root, AtMs: &at})
	case "turn/completed":
		if r.binding("turn", n.ThreadID+"/"+turn) == "" {
			return nil
		}
		if err := r.bind("active", n.ThreadID, ""); err != nil {
			return err
		}
		if root != Root(n.ThreadID, turn) {
			op := Hash("child", n.ThreadID, turn)
			return r.Confirm(root, op, op, nil)
		}
		kind := wire.Close
		if r.binding("orphan-child", n.ThreadID) != "" {
			kind = wire.ChildClose
		}
		at := nativeTime(n.Turn.Ended, turn, false)
		return r.Record(wire.CreditEvent{Kind: kind, Turn: root, AtMs: &at})
	}
	if n.Item.ID == "" {
		return nil
	}
	if n.Item.Type == "collabAgentToolCall" {
		for _, child := range n.Item.Receivers {
			if isID(child) && n.Item.Tool == "spawnAgent" {
				if err := r.BindChild(child, root); err != nil {
					return err
				}
			}
		}
		return nil
	}
	op := Hash("tool", n.ThreadID, turn, n.Item.ID)
	external := false
	switch n.Item.Type {
	case "mcpToolCall":
		if method == "item/completed" && (n.Item.Server == "yijie_web" || n.Item.Server == "yijie_media") {
			if physical := linkedPhysical(n.Item.Result, "", n.ThreadID); physical != "" && r.binding("pending-tool", op) == "commandExecution" {
				return r.Record(wire.CreditEvent{Kind: wire.CommandLink, Turn: root, Operation: op, RelatedOperation: &physical, Version: Version})
			}
		}
		// Connector accounts are user-funded, regardless of the server or tool
		// name. YiJie-owned web and media adapters record their physical calls.
		return nil
	case "dynamicToolCall", "imageGeneration":
		external = true
	case "commandExecution":
		external = !localCommandItem(n.Item.Command, n.Item.CommandActions)
	default:
		return nil
	}
	if !external {
		// Native may supply the command classification only on completion.
		// Close its original placeholder when the completed item proves it
		// was entirely local; an ordinary local item never opens one.
		if method == "item/completed" && n.Item.Type == "commandExecution" && r.binding("pending-tool", op) == "commandExecution" {
			if strings.EqualFold(n.Item.Status, "declined") {
				return r.Confirm(root, op, op, nil)
			}
			original := r.binding("command-source", op)
			if original != "" && !matchesCommandDigest(original, n.Item.Command, n.Item.CommandActions) {
				return r.commandFee(root, op, linkedPhysical(nil, n.Item.Output, n.ThreadID))
			}
			return r.Confirm(root, op, op, nil)
		}
		return nil
	}
	if method == "item/started" {
		source := n.Item.Type
		for _, field := range []string{n.Item.Server, n.Item.Tool} {
			if field != "" && len(field) <= 100 && strings.IndexFunc(field, func(r rune) bool {
				return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.')
			}) < 0 {
				source += "/" + field
			}
		}
		return r.save(func(tx *bolt.Tx) error {
			b := tx.Bucket(bindings)
			if err := b.Put([]byte(Hash("pending-tool", op)), []byte(source)); err != nil {
				return err
			}
			if observed := commandEvidenceText(n.Item.Command, n.Item.CommandActions); n.Item.Type == "commandExecution" && observed != "" {
				key := []byte(Hash("command-source", op))
				if b.Get(key) == nil {
					if err := b.Put(key, []byte(Hash("native-command", observed))); err != nil {
						return err
					}
				}
			}
			return enqueue(tx, wire.CreditEvent{Kind: wire.Open, Turn: root, Operation: op, Version: Version, Basis: &source})
		})
	}
	if err := r.Open(root, op); err != nil {
		return err
	}
	// A confirmed declined invocation cannot have a supplier fee.
	if method == "item/completed" && strings.EqualFold(n.Item.Status, "declined") {
		return r.Confirm(root, op, op, nil)
	}
	if method == "item/completed" && n.Item.Type == "commandExecution" {
		return r.commandFee(root, op, linkedPhysical(nil, n.Item.Output, n.ThreadID))
	}
	return nil
}
