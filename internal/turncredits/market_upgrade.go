package turncredits

import (
	"encoding/json"
	"regexp"
	"strings"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
)

// The old dispatcher wrote serviceID/physicalToolName. Native observation
// used its item type as the first segment. Identify the producer by that
// shape: the exclusion applies to every connector, even after uninstallation.
var legacyConnectorPair = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

func legacyMarketSource(source string) bool {
	producer, _, _ := strings.Cut(source, "/")
	switch producer {
	case "mcpToolCall":
		return true
	case "dynamicToolCall", "commandExecution", "imageGeneration":
		return false
	default:
		return legacyConnectorPair.MatchString(source)
	}
}

// This is a local policy confirmation with no supplier lines. Replays use the
// same key and can neither change the grant nor hide another pending operation.
func (r *Recorder) excludeLegacyMarket(turn, op string) (wire.CreditReply, error) {
	return r.request(wire.CreditRequest{Event: &wire.CreditEvent{Kind: wire.Confirm,
		Turn: turn, Operation: op, Receipt: Hash("user-funded-market", op), Version: Version, Lines: []wire.CreditLine{}}})
}

func (r *Recorder) deliver(e wire.CreditEvent) (wire.CreditReply, error) {
	reply, err := r.request(wire.CreditRequest{Event: &e})
	if err == nil && reply.Ok && e.Kind == wire.Open && legacyMarketSource(r.binding("pending-tool", e.Operation)) {
		return r.excludeLegacyMarket(e.Turn, e.Operation)
	}
	return reply, err
}

// Scan one bounded page per worker tick after the queue has drained. Queued
// old opens delivered later pass through deliver above, including review replay.
func (r *Recorder) reconcileLegacyMarket(after string) (string, bool) {
	reply, err := r.request(wire.CreditRequest{Query: &wire.CreditQuery{PendingAfter: &after}})
	if err != nil || !reply.Ok || reply.Pending == nil {
		return after, false
	}
	for _, op := range *reply.Pending {
		source := r.binding("pending-tool", op.Operation)
		var applied wire.CreditReply
		legacyClosed := op.Version != nil && *op.Version == legacyVersion && op.Closed != nil && *op.Closed
		switch {
		case legacyMarketSource(source):
			applied, err = r.excludeLegacyMarket(op.Turn, op.Operation)
		case op.Version != nil && *op.Version == legacyVersion && r.binding("legacy-media", op.Turn+"/"+op.Operation) != "":
			var e wire.CreditEvent
			if json.Unmarshal([]byte(r.binding("legacy-media", op.Turn+"/"+op.Operation)), &e) != nil {
				return after, false
			}
			applied, err = r.request(wire.CreditRequest{Event: &e})
		case legacyClosed && source == "commandExecution":
			e := wire.CreditEvent{Kind: wire.Confirm, Turn: op.Turn, Operation: op.Operation, Receipt: Hash("unknown-command", op.Operation), Version: Version, Basis: strptr("fixed_command"), Lines: []wire.CreditLine{{Meter: "policy.native.unknown", Quantity: 1}}}
			if r.binding("old-command-zero", op.Operation) != "" {
				e.Receipt = op.Operation
				e.Lines = nil
				e.Basis = nil
			}
			if physical := r.binding("old-command-link", op.Operation); physical != "" {
				link := wire.CreditEvent{Kind: wire.CommandLink, Turn: op.Turn, Operation: op.Operation, RelatedOperation: &physical, Version: Version}
				if a, err := r.request(wire.CreditRequest{Event: &link}); err != nil || !a.Ok {
					return after, false
				}
			}
			applied, err = r.request(wire.CreditRequest{Event: &e})
		case legacyClosed && r.binding("review", op.Turn) == "":
			e := wire.CreditEvent{Kind: wire.Waive, Turn: op.Turn, Operation: op.Operation, Version: Version, Basis: strptr("legacy_evidence_lost")}
			applied, err = r.request(wire.CreditRequest{Event: &e})
		default:
			after = op.Operation
			continue
		}
		if err != nil || !applied.Ok {
			return after, false
		}
		after = op.Operation
	}
	return after, len(*reply.Pending) < 128
}

// Only an existing pending legacy operation can consume this local product fact.
// No task is submitted, queried, or created by this index.
func (r *Recorder) IndexMediaFact(e wire.CreditEvent) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return r.bind("legacy-media", e.Turn+"/"+e.Operation, string(data))
}
