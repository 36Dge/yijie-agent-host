package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	media "github.com/36Dge/yijie-agent-host/internal/contracts/mediageneration"
)

type mediaGenerationService interface {
	GenerateImage(context.Context, media.GenerateRequest) media.GenerateResult
}

type imageInputRejectionService interface {
	RejectImageInput(context.Context, media.RejectInputRequest) error
}

func (h *sessionHandler) generateImage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	service, ok := h.service.(mediaGenerationService)
	if !ok {
		http.NotFound(w, r)
		return
	}
	var input media.GenerateRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Validate() != nil {
		http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
		return
	}
	result := service.GenerateImage(r.Context(), input)
	if result.Validate() != nil {
		http.Error(w, `{"error":"media_result_unavailable"}`, http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}

func (h *sessionHandler) rejectImageInput(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	service, ok := h.service.(imageInputRejectionService)
	if !ok {
		http.NotFound(w, r)
		return
	}
	var input media.RejectInputRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Validate() != nil {
		http.Error(w, "invalid rejection", http.StatusBadRequest)
		return
	}
	if err := service.RejectImageInput(r.Context(), input); err != nil {
		http.Error(w, "image turn stop unconfirmed", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
