package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/36Dge/yijie-agent-host/internal/turncredits"
	"strings"
	"unicode"

	"github.com/36Dge/yijie-agent-host/internal/codex"
	"github.com/rivo/uniseg"
	"golang.org/x/text/unicode/norm"
)

var (
	ErrTitleOperationConflict = errors.New("title operation conflicts with another input")
	ErrTitleUnavailable       = errors.New("title generation is unavailable")
	ErrTitleOutputInvalid     = errors.New("title output is invalid")
)

type TitleGenerator interface {
	GenerateTitle(context.Context, string) (string, error)
}

type TitleResult struct {
	OperationID string
	Title       string
}

type titleOperation struct {
	inputSHA256 string
	result      TitleResult
	pending     bool
	failed      bool
}

type titleOperationKey struct{ sessionID, operationID string }

func WithTitleGenerator(generator TitleGenerator) ServiceOption {
	return func(service *Service) { service.titleGenerator = generator }
}

func (s *Service) GenerateTitle(ctx context.Context, sessionID, operationID, input string) (TitleResult, error) {
	if s.ChatModelsV2Enabled() {
		s.modelOperationMu.Lock()
		defer s.modelOperationMu.Unlock()
	}
	if err := s.requireOrdinaryPurpose(sessionID); err != nil {
		return TitleResult{}, err
	}
	if err := requireUUID("agent_session_id", sessionID); err != nil {
		return TitleResult{}, err
	}
	if err := requireUUID("operation_id", operationID); err != nil {
		return TitleResult{}, err
	}
	input = strings.TrimSpace(input)
	if input == "" || len([]byte(input)) > 8<<10 {
		return TitleResult{}, ErrInvalidArgument
	}
	record, err := s.store.Get(sessionID)
	if err != nil {
		return TitleResult{}, err
	}
	if record.ModelProfile != "" {
		ctx = codex.WithModelProfile(ctx, record.ModelProfile)
	}
	digestBytes := sha256.Sum256([]byte(input))
	digest := hex.EncodeToString(digestBytes[:])
	s.titleMu.Lock()
	key := titleOperationKey{sessionID: sessionID, operationID: operationID}
	if existing := s.titleOperations[key]; existing != nil {
		if existing.inputSHA256 != digest {
			s.titleMu.Unlock()
			return TitleResult{}, ErrTitleOperationConflict
		}
		if existing.pending || existing.failed {
			s.titleMu.Unlock()
			return TitleResult{}, ErrTitleUnavailable
		}
		result := existing.result
		s.titleMu.Unlock()
		return result, nil
	}
	// A queued title has only a session reference. In the candidate, a missing
	// durable profile is not permission to infer a replacement model. Completed
	// receipts above remain read-only even when execution is paused or retired.
	if s.ChatModelsV2Enabled() && (record.ModelProfile == "" || s.checkModelRequest(ctx, record) != nil) {
		s.titleMu.Unlock()
		return TitleResult{}, ErrTitleUnavailable
	}
	s.titleOperations[key] = &titleOperation{inputSHA256: digest, pending: true}
	s.titleMu.Unlock()

	if s.titleGenerator == nil {
		s.finishTitleOperation(key, TitleResult{}, false)
		return TitleResult{}, ErrTitleUnavailable
	}
	if original := codex.CreditOrigin(ctx); s.turnCredits != nil && original != "" {
		if !validUUID(original) || record.ActiveTurnID != original {
			s.finishTitleOperation(key, TitleResult{}, false)
			return TitleResult{}, ErrTurnNotActive
		}
		root := s.turnCredits.RootFor(record.CodexThreadID, original)
		op := turncredits.Hash("title", sessionID, operationID)
		if err := s.turnCredits.Open(root, op); err != nil {
			s.finishTitleOperation(key, TitleResult{}, false)
			return TitleResult{}, err
		}
		defer s.turnCredits.Confirm(root, op, op, nil)
		ctx = codex.WithCreditOrigin(ctx, root)
	}
	rawTitle, err := s.titleGenerator.GenerateTitle(ctx, input)
	if err != nil {
		s.finishTitleOperation(key, TitleResult{}, false)
		return TitleResult{}, ErrTitleUnavailable
	}
	title, err := sanitizeGeneratedTitle(rawTitle)
	if err != nil {
		s.finishTitleOperation(key, TitleResult{}, false)
		return TitleResult{}, err
	}
	result := TitleResult{OperationID: operationID, Title: title}
	s.finishTitleOperation(key, result, true)
	return result, nil
}

func (s *Service) finishTitleOperation(key titleOperationKey, result TitleResult, success bool) {
	s.titleMu.Lock()
	defer s.titleMu.Unlock()
	operation := s.titleOperations[key]
	if operation != nil {
		operation.pending = false
		operation.failed = !success
		if success {
			operation.result = result
		}
	}
}

func sanitizeGeneratedTitle(value string) (string, error) {
	value = norm.NFC.String(strings.TrimSpace(value))
	if value == "" || !norm.NFC.IsNormalString(value) || strings.ContainsAny(value, "\r\n<>#*_~`|[]{}") {
		return "", ErrTitleOutputInvalid
	}
	for _, character := range value {
		if unicode.IsControl(character) || unicode.Is(unicode.Bidi_Control, character) {
			return "", ErrTitleOutputInvalid
		}
	}
	graphemes := uniseg.NewGraphemes(value)
	count := 0
	for graphemes.Next() {
		count++
	}
	if count < 1 || count > 40 {
		return "", ErrTitleOutputInvalid
	}
	return value, nil
}
