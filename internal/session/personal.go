package session

import (
	"context"
	"github.com/36Dge/yijie-agent-host/internal/personalaccount"
	"github.com/google/uuid"
)

func WithPersonalAdmissions(c *personalaccount.Client, owner, tenant string) ServiceOption {
	return func(s *Service) { s.personalAdmissions = c; s.personalOwner = owner; s.personalTenant = tenant }
}

type personalExpertSubmission struct{}

func (s *Service) confirmPersonalTurn(ctx context.Context, operation, thread, turn string) error {
	if s.personalAdmissions == nil {
		return nil
	}
	if s.turnCredits == nil {
		return ErrSessionNotUsable
	}
	send, err := uuid.Parse(operation)
	if err != nil {
		return ErrInvalidArgument
	}
	t, err := uuid.Parse(thread)
	if err != nil {
		return ErrInvalidArgument
	}
	v, err := uuid.Parse(turn)
	if err != nil {
		return ErrInvalidArgument
	}
	return s.turnCredits.BindPersonalTurn(ctx, send, t, v)
}
