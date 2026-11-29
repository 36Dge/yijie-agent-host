package turncredits

import (
	"encoding/json"
	"strings"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

func strptr(v string) *string { return &v }
func (r *Recorder) openSource(turn, op, source string) error {
	return r.Record(wire.CreditEvent{Kind: wire.Open, Turn: turn, Operation: op, Version: Version, Basis: strptr(source)})
}
func (r *Recorder) ArmMedia(turn, op, meter string, quantity int64, maxWait time.Duration) error {
	until := time.Now().Add(maxWait).UnixMilli()
	return r.Record(wire.CreditEvent{Kind: wire.Arm, Turn: turn, Operation: op, Version: Version, AtMs: &until, Lines: []wire.CreditLine{{Meter: meter, Quantity: quantity}}})
}
func (r *Recorder) EstimateMedia(turn, op string) error {
	return r.Record(wire.CreditEvent{Kind: wire.Estimate, Turn: turn, Operation: op, Version: Version})
}
func (r *Recorder) EstimateMediaWithLine(turn, op, meter string, quantity int64) error {
	return r.Record(wire.CreditEvent{Kind: wire.Estimate, Turn: turn, Operation: op, Version: Version, Lines: []wire.CreditLine{{Meter: meter, Quantity: quantity}}})
}
func (r *Recorder) WaiveLostWeb(key, id string) error {
	root := r.binding("web-dispatch", key)
	if root == "" {
		return nil
	}
	return r.Record(wire.CreditEvent{Kind: wire.Waive, Turn: root, Operation: "web:" + id, Version: Version, Basis: strptr("web_lost_response")})
}
func nativeTime(seconds *int64, turn string, start bool) int64 {
	if seconds != nil && *seconds > 0 && *seconds < 1<<40 {
		return *seconds * 1000
	}
	if start {
		if id, err := uuid.Parse(turn); err == nil && id.Version() == 7 {
			sec, nano := id.Time().UnixTime()
			return time.Unix(sec, nano).UnixMilli()
		}
	}
	return time.Now().UnixMilli()
}

// Link only an exact structured execution result. The ledger separately
// requires a priced physical operation in this same account and turn.
func linkedPhysical(raw json.RawMessage, output, thread string) string {
	if len(raw) == 0 {
		if len(output) > 64<<10 {
			return ""
		}
		raw = json.RawMessage(strings.TrimSpace(output))
	}
	if len(raw) == 0 || len(raw) > 64<<10 {
		return ""
	}
	var v struct {
		Object   string `json:"object"`
		ID       string `json:"id"`
		Model    string `json:"model"`
		Code     string `json:"code"`
		Artifact string `json:"artifact_id"`
		Video    string `json:"video_operation_id"`
		Meta     map[string]struct {
			Operation string `json:"operation_id"`
		} `json:"_meta"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	if v.Object == "response" && v.ID != "" && len(v.ID) <= 200 {
		switch v.Model {
		case "MiniMax-M3", "MiniMax-M3.1-Flash":
			return Hash("minimax", v.ID)
		case "kimi-k3.1-pro", "kimi-k3":
			return Hash("kimi", v.ID)
		}
	}
	for _, k := range []string{"ai.yijie/deep-search-receipt", "ai.yijie/fetch-receipt"} {
		if id := v.Meta[k].Operation; isID(id) {
			return "web:" + id
		}
	}
	switch v.Code {
	case "ok", "provider_pending", "outcome_unknown", "delivery_unconfirmed", "existing_operation":
		if isID(v.Video) {
			return Hash("seedance", thread, v.Video)
		}
		if v.Code == "ok" && isID(v.Artifact) {
			return Hash("seedream", v.Artifact)
		}
	}
	if len(v.Structured) > 0 && len(v.Structured) < len(raw) {
		return linkedPhysical(v.Structured, "", thread)
	}
	return ""
}
func (r *Recorder) commandFee(root, op, physical string) error {
	return r.save(func(tx *bolt.Tx) error {
		if physical != "" && physical != op {
			if err := enqueue(tx, wire.CreditEvent{Kind: wire.CommandLink, Turn: root, Operation: op, RelatedOperation: &physical, Version: Version}); err != nil {
				return err
			}
		}
		return enqueue(tx, wire.CreditEvent{Kind: wire.Confirm, Turn: root, Operation: op, Receipt: Hash("unknown-command", op), Version: Version,
			Basis: strptr("fixed_command"), Lines: []wire.CreditLine{{Meter: "policy.native.unknown", Quantity: 1}}})
	})
}
