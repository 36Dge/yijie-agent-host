package supplierhttp

import (
	"net/http"
	"net/http/httptrace"
	"sync"
)

// Observe the original physical POST only. An HTTP response also proves that
// dispatch occurred with transports which do not implement httptrace.
func Observe(req *http.Request, onSend func()) (*http.Request, func()) {
	if onSend == nil {
		return req, func() {}
	}
	var once sync.Once
	sent := func() { once.Do(onSend) }
	trace := &httptrace.ClientTrace{WroteHeaders: sent, WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			sent()
		}
	}}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), sent
}
