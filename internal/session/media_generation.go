package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	creditswire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/36Dge/yijie-agent-host/internal/turncredits"
	"time"

	"github.com/36Dge/yijie-agent-host/internal/artifact"
	media "github.com/36Dge/yijie-agent-host/internal/contracts/mediageneration"
	"github.com/36Dge/yijie-agent-host/internal/imagegen"
)

func imageResult(code media.GenerateCode) media.GenerateResult {
	result := media.GenerateResult{Source: "builtin", Status: media.GenerateStatusBlocked, Code: code, NextAction: media.NextActionReportFailure}
	switch code {
	case media.GenerateCodeExpertRequired:
		result.NextAction = media.NextActionUseExpert
	case media.GenerateCodeOutcomeUnknown:
		result.Status = media.GenerateStatusUnknown
	case media.GenerateCodeGenerationFailed, media.GenerateCodeContentRejected:
		result.Status = media.GenerateStatusFailed
	}
	return result
}

// GenerateImage is the only active builtin image producer. It accepts the
// generated MCP bridge contract, never legacy DynamicToolCall/HostImage RPCs.
func (s *Service) GenerateImage(ctx context.Context, req media.GenerateRequest) media.GenerateResult {
	if req.Validate() != nil || requireUUID("thread_id", req.ThreadId) != nil || requireUUID("turn_id", req.TurnId) != nil {
		return imageResult(media.GenerateCodeInputUnsupported)
	}
	if s.imageGenerator == nil || s.artifacts == nil {
		return imageResult(media.GenerateCodeServiceUnavailable)
	}
	if ctx.Err() != nil {
		return imageResult(media.GenerateCodeCancelled)
	}
	record, code := s.boundBuiltinImageRecord(ctx, req.ThreadId, req.TurnId)
	if code != "" {
		return imageResult(code)
	}
	encoded, _ := json.Marshal(req.Input)
	digest := fmt.Sprintf("%x", sha256.Sum256(encoded))
	s.imageMu.Lock()
	turn := s.imageTurns[req.ThreadId]
	if turn == nil || turn.sessionID != record.AgentSessionID || turn.turnID != req.TurnId || turn.stopped || turn.context.Err() != nil {
		s.imageMu.Unlock()
		return imageResult(media.GenerateCodeCancelled)
	}
	if turn.route != "builtin" {
		s.imageMu.Unlock()
		return imageResult(media.GenerateCodeExpertRequired)
	}
	stop := turn.failureStop
	if stop != nil && !turn.called {
		s.imageMu.Unlock()
		_ = stop.wait(ctx)
		return imageResult(media.GenerateCodeInputUnsupported)
	}
	if turn.called {
		result := imageResult(media.GenerateCodeStatePending)
		result.NextAction = media.NextActionReportFailure
		if digest != turn.inputDigest {
			result = imageResult(media.GenerateCodeOperationConflict)
		} else if turn.result != nil {
			result = *turn.result
		}
		s.imageMu.Unlock()
		if stop != nil {
			_ = stop.wait(ctx)
		}
		return s.refreshImageReceipt(record.AgentSessionID, result)
	}
	if len(turn.references) > 1 || (req.Input.UseCurrentReference && (len(turn.references) != 1 || (turn.references[0].mediaType != "image/png" && turn.references[0].mediaType != "image/jpeg"))) {
		stop := s.stopImageOnFailureLocked(req.ThreadId, turn)
		s.imageMu.Unlock()
		_ = stop.wait(ctx)
		return imageResult(media.GenerateCodeInputUnsupported)
	}
	request := imagegen.Request{Prompt: req.Input.Prompt, Mode: imagegen.ModeTextToImage}
	if req.Input.UseCurrentReference {
		request.Mode = imagegen.ModeSubject
		request.ReferenceDataURL = turn.references[0].dataURL
	}
	turn.called, turn.inputDigest = true, digest
	turnContext := turn.context
	s.imageMu.Unlock()

	result := s.executeBuiltinImage(ctx, turnContext, record, req.TurnId, request, turn)
	return s.completeImageCall(ctx, req.ThreadId, turn, result)
}

func (s *Service) boundBuiltinImageRecord(ctx context.Context, threadID, turnID string) (Record, media.GenerateCode) {
	record, err := s.store.GetByThread(threadID)
	if err != nil || record.Purpose == purposeDraft || record.CleanupOperationID != "" {
		return Record{}, media.GenerateCodeCancelled
	}
	// A stale builtin definition in history must respect the stored selection.
	binding, err := s.store.expertBinding(record.AgentSessionID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Record{}, media.GenerateCodeServiceUnavailable
	}
	if binding.Expert != nil || binding.PendingOperation != "" {
		return Record{}, media.GenerateCodeExpertRequired
	}
	if code := s.awaitImageTurnBinding(ctx, record.AgentSessionID, threadID, turnID); code != "" {
		return Record{}, code
	}
	record, err = s.store.GetByThread(threadID)
	if err != nil || record.ActiveTurnID != turnID || record.CleanupOperationID != "" {
		return Record{}, media.GenerateCodeCancelled
	}
	return record, ""
}

// RejectImageInput is called by the authenticated MCP gateway before it returns
// an input rejection to the model. Reserve the stop under the same lock as a
// paid dispatch, then wait for the native turn interrupt outside that lock.
func (s *Service) RejectImageInput(ctx context.Context, req media.RejectInputRequest) error {
	if !validUUID(req.ThreadId) || !validUUID(req.TurnId) {
		return ErrInvalidArgument
	}
	if s.imageGenerator == nil || s.artifacts == nil {
		return ErrSessionNotUsable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record, code := s.boundBuiltinImageRecord(ctx, req.ThreadId, req.TurnId)
	switch code {
	case media.GenerateCodeExpertRequired, media.GenerateCodeCancelled:
		return nil
	case "":
	default:
		return ErrSessionNotUsable
	}
	s.imageMu.Lock()
	turn := s.imageTurns[req.ThreadId]
	if turn == nil || turn.sessionID != record.AgentSessionID || turn.turnID != req.TurnId || turn.route != "builtin" || turn.stopped {
		s.imageMu.Unlock()
		return nil
	}
	stop := turn.failureStop
	if !turn.called {
		stop = s.stopImageOnFailureLocked(req.ThreadId, turn)
	}
	s.imageMu.Unlock()
	if stop == nil { // A valid call already owns the provider attempt.
		return nil
	}
	return stop.wait(ctx)
}

// A second call shares the outcome of the original interrupt, including an
// unconfirmed native stop. No caller can reopen image admission for this turn.
type imageFailureStop struct {
	done chan struct{}
	err  error
}

func (stop *imageFailureStop) wait(ctx context.Context) error {
	select {
	case <-stop.done:
		return stop.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reserve the failure atomically with input validation or receipt publication.
// The native interrupt waits for the terminal notification, which also uses
// imageMu. Run it independently of that lock and of the cancelled MCP request.
func (s *Service) stopImageOnFailureLocked(threadID string, turn *imageTurn) *imageFailureStop {
	if turn.failureStop != nil {
		return turn.failureStop
	}
	stop := &imageFailureStop{done: make(chan struct{})}
	turn.failureStop = stop
	if turn.videoAdmitted {
		close(stop.done)
		return stop
	}
	turnID := turn.turnID
	go func() {
		defer close(stop.done)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stop.err = s.runtime.InterruptTurn(ctx, threadID, turnID)
		if stop.err != nil {
			s.logger.Warn("native image turn stop unconfirmed")
		}
	}()
	return stop
}

func (s *Service) completeImageCall(ctx context.Context, threadID string, turn *imageTurn, result media.GenerateResult) media.GenerateResult {
	var stop *imageFailureStop
	s.imageMu.Lock()
	if s.imageTurns[threadID] == turn {
		// executeBuiltinImage arbitrates cancellation against publication under
		// imageMu. A later stop cannot rewrite an already delivered receipt.
		turn.result = &result
		if !turn.stopped && result.NextAction == media.NextActionReportFailure && result.Code != media.GenerateCodeCancelled {
			stop = s.stopImageOnFailureLocked(threadID, turn)
		}
	}
	s.imageMu.Unlock()
	if stop != nil {
		_ = stop.wait(ctx)
	}
	return s.refreshImageReceipt(turn.sessionID, result)
}

// The MCP HTTP connection is independent of native notifications/RPC replies.
// Wait only for an operation already prepared by Host, never bind from model
// metadata. Native binding, cancellation, and the bounded timeout settle it.
func (s *Service) awaitImageTurnBinding(ctx context.Context, sessionID, threadID, turnID string) media.GenerateCode {
	s.imageMu.Lock()
	turn := s.imageTurns[threadID]
	if turn == nil || turn.sessionID != sessionID || turn.stopped || turn.context.Err() != nil {
		s.imageMu.Unlock()
		return media.GenerateCodeCancelled
	}
	bound, turnContext, id := turn.bound, turn.context, turn.turnID
	s.imageMu.Unlock()
	if id != "" {
		if id != turnID {
			return media.GenerateCodeCancelled
		}
		return ""
	}
	timer := time.NewTimer(media.BindingWaitMilliseconds * time.Millisecond)
	defer timer.Stop()
	select {
	case <-bound:
		return "" // caller revalidates the persisted/native identity under lock
	case <-ctx.Done():
		return media.GenerateCodeCancelled
	case <-turnContext.Done():
		return media.GenerateCodeCancelled
	case <-timer.C:
		return media.GenerateCodeStatePending
	}
}

func (s *Service) executeBuiltinImage(ctx, turnContext context.Context, record Record, turnID string, request imagegen.Request, turn *imageTurn) media.GenerateResult {
	artifactID, err := newUUID()
	if err != nil {
		return imageResult(media.GenerateCodeServiceUnavailable)
	}
	itemID, ordinal := "provider-image-"+artifactID, 0
	s.imageMu.Lock()
	if s.imageTurns[record.CodexThreadID] != turn || turn.stopped || turnContext.Err() != nil || ctx.Err() != nil {
		s.imageMu.Unlock()
		return imageResult(media.GenerateCodeCancelled)
	}
	if s.publishV3(record, Event{TurnID: turnID, ItemID: itemID, EventType: EventItemArtifactStarted, Payload: EventPayload{ArtifactID: artifactID, Kind: "image", Provenance: "provider", Status: "in_progress", Ordinal: &ordinal, DisplayName: imagegen.DisplayName("image/png")}}) != nil {
		s.imageMu.Unlock()
		return imageResult(media.GenerateCodeServiceUnavailable)
	}
	turn.artifactID, turn.artifactItemID = artifactID, itemID
	s.imageMu.Unlock()
	providerContext, cancel := context.WithCancel(turnContext)
	stop := context.AfterFunc(ctx, cancel)
	if meter := s.turnCredits; meter != nil {
		root := meter.RootFor(record.CodexThreadID, turnID)
		op := turncredits.Hash("seedream", artifactID)
		request.Meter = &imagegen.Meter{BeforeDispatch: func() error { return meter.Open(root, op) },
			Dispatched: func() { _ = meter.ArmMedia(root, op, "ark.seedream5.output.small", 1, 3*time.Minute) },
			Estimate:   func() { _ = meter.EstimateMedia(root, op) },
			Generated: func(receipt string, w, h int) {
				if receipt == "" {
					receipt = op
				}
				size := "small"
				if int64(w)*int64(h) > 2610000 {
					size = "large"
				}
				_ = meter.Confirm(root, op, turncredits.Hash("ark-image", receipt), []creditswire.CreditLine{{Meter: "ark.seedream5.output." + size, Quantity: 1}})
			},
			NoCharge: func() { _ = meter.Confirm(root, op, op, nil) }}
	}
	content, generateErr := s.imageGenerator.Generate(providerContext, request)
	stop()
	interrupted := providerContext.Err() != nil || ctx.Err() != nil
	cancel()
	if interrupted {
		generateErr = &imagegen.ProviderError{Code: imagegen.ErrorRequestCanceled}
	}
	if generateErr != nil {
		s.imageMu.Lock()
		s.finishImageFailureLocked(record, turn, providerFailureCode(generateErr), imagegen.Diagnostic(generateErr))
		s.imageMu.Unlock()
		switch imagegen.ErrorCode(generateErr) {
		case imagegen.ErrorAuthentication, imagegen.ErrorBalance:
			return imageResult(media.GenerateCodeServiceUnavailable)
		case imagegen.ErrorRequestCanceled:
			return imageResult(media.GenerateCodeCancelled)
		case imagegen.ErrorContentRejected:
			return imageResult(media.GenerateCodeContentRejected)
		case imagegen.ErrorTimeout, imagegen.ErrorUnavailable, imagegen.ErrorInvalidResponse:
			return imageResult(media.GenerateCodeOutcomeUnknown)
		default:
			return imageResult(media.GenerateCodeGenerationFailed)
		}
	}
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	if s.imageTurns[record.CodexThreadID] != turn || turn.stopped || turnContext.Err() != nil || ctx.Err() != nil {
		s.finishImageFailureLocked(record, turn, "turn_interrupted", "Image delivery was interrupted.")
		return imageResult(media.GenerateCodeCancelled)
	}
	name := imagegen.DisplayName(content.MediaType)
	if err = s.artifacts.Put(artifact.Manifest{SessionID: record.AgentSessionID, ArtifactID: artifactID, Kind: "image", DisplayName: name, MediaType: content.MediaType, Content: content.Bytes}); err != nil {
		s.finishImageFailureLocked(record, turn, artifactFailureCode(err), "Generated image delivery is unavailable.")
		return imageResult(media.GenerateCodeOutcomeUnknown)
	}
	hash, size := sha256.Sum256(content.Bytes), int64(len(content.Bytes))
	turn.artifactFinished = true
	err = s.publishV3(record, Event{TurnID: turnID, ItemID: itemID, EventType: EventItemArtifactCompleted, Payload: EventPayload{
		ArtifactID: artifactID, Kind: "image", Provenance: "provider", Status: "ready", Ordinal: &ordinal,
		DisplayName: name, MediaType: content.MediaType, SizeBytes: &size, SHA256: fmt.Sprintf("%x", hash),
		ContentHref: fmt.Sprintf("/v3/agent-sessions/%s/artifacts/%s/content", record.AgentSessionID, artifactID),
	}})
	if err != nil {
		return imageResult(media.GenerateCodeOutcomeUnknown)
	}
	return media.GenerateResult{Status: media.GenerateStatusStaged, Code: media.GenerateCodeOk, Source: "builtin", ArtifactId: &artifactID, NextAction: media.NextActionCheckArtifact}
}

func (s *Service) refreshImageReceipt(session string, result media.GenerateResult) media.GenerateResult {
	if result.Code == media.GenerateCodeOk && result.ArtifactId != nil && s.artifacts.Status(session, *result.ArtifactId) == "committed" {
		result.Status = media.GenerateStatusCommitted
	}
	return result
}
