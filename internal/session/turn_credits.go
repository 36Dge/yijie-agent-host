package session

import (
	"context"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	video "github.com/36Dge/yijie-agent-host/internal/contracts/videogeneration"
	"github.com/36Dge/yijie-agent-host/internal/turncredits"
	"github.com/36Dge/yijie-agent-host/internal/videogen"
	bolt "go.etcd.io/bbolt"
	"time"
)

func WithTurnCredits(r *turncredits.Recorder) ServiceOption {
	return func(s *Service) { s.turnCredits = r }
}
func (s *Service) ReadCredits(ctx context.Context, thread, turn string) (wire.CreditView, error) {
	if s.turnCredits == nil {
		return wire.CreditView{}, ErrSessionNotUsable
	}
	root := ""
	if thread != "" || turn != "" {
		if requireUUID("thread", thread) != nil || requireUUID("turn", turn) != nil {
			return wire.CreditView{}, ErrInvalidArgument
		}
		root = turncredits.Root(thread, turn)
	}
	return s.turnCredits.View(ctx, root)
}

// Reuse the previous Host's persistent task identity before applying the
// missing-evidence rule to pre-migration operations.
func (s *Store) IndexCreditVideoHistory(credits *turncredits.Recorder) error {
	return s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(videoOperationsBucket)
		if b == nil {
			return nil
		}
		return b.ForEach(func(key, raw []byte) error {
			o, err := decodeVideoOperation(raw, key)
			if err != nil {
				return err
			}
			root := credits.RootFor(o.ThreadID, o.RootID)
			op := turncredits.Hash("seedance", o.ThreadID, o.RootID)
			e := wire.CreditEvent{Turn: root, Operation: op, Version: turncredits.Version}
			switch {
			case o.Phase == videoCancelled || o.Phase == videoRejected || o.ProviderStatus == video.ProviderStatusFailed || o.ProviderStatus == video.ProviderStatusCancelled:
				e.Kind, e.Receipt = wire.Confirm, op
			case videogen.ValidTaskID(o.TaskID):
				due := time.Unix(o.CreatedAt, 0).Add(7 * 24 * time.Hour).UnixMilli()
				if o.ProviderStatus == video.ProviderStatusSucceeded || o.ProviderStatus == video.ProviderStatusExpired {
					due = time.Now().UnixMilli()
				}
				meter, qty := videogen.Estimate(videogen.Task{Resolution: o.CreditResolution, Ratio: o.CreditRatio, Duration: o.CreditDuration}, videogen.Dimensions{Width: o.FirstFrameWidth, Height: o.FirstFrameHeight})
				e.Kind, e.AtMs, e.Lines = wire.Arm, &due, []wire.CreditLine{{Meter: meter, Quantity: qty}}
			default:
				return nil
			}
			return credits.IndexMediaFact(e)
		})
	})
}
