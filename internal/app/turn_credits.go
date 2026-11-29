package app

import (
	"context"
	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"net/http"
)

type creditsReader interface {
	ReadCredits(context.Context, string, string) (wire.CreditView, error)
}

func registerTurnCredits(mux *http.ServeMux, h *sessionHandler) {
	service, ok := h.service.(creditsReader)
	if !ok {
		return
	}
	handler := h.authorize(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		v, err := service.ReadCredits(r.Context(), r.PathValue("thread"), r.PathValue("turn"))
		if err != nil {
			writeNestedError(w, 503, "unavailable", "Local credits unavailable")
			return
		}
		writeJSON(w, 200, v)
	}))
	mux.Handle("GET /v1/credits/account", handler)
	mux.Handle("GET /v1/credits/threads/{thread}/turns/{turn}", handler)
}
