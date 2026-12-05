package turncredits

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	wire "github.com/36Dge/yijie-agent-host/internal/contracts/turncredits"
	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

type providerRoute struct{ name, key, base string }
type ModelObserver struct {
	server  *http.Server
	BaseURL string
}

func StartModelObserver(rec *Recorder, miniKey, kimiKey, verification string) (*ModelObserver, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	client := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []providerRoute{{"minimax", miniKey, "https://api.minimaxi.com/v1"}, {"kimi", kimiKey, "https://api.moonshot.cn/v1"}} {
		if p.key == "" {
			continue
		}
		if verification != "" {
			if verification != "http://127.0.0.1:18083/v1" {
				ln.Close()
				return nil, errors.New("unrecognized verification route")
			}
			p.base = verification
		}
		for _, route := range []string{"/responses", "/models"} {
			mux.HandleFunc("/"+p.name+"/v1"+route, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+p.key)) != 1 {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if (route == "/responses" && r.Method != http.MethodPost) || (route == "/models" && r.Method != http.MethodGet) || r.URL.RawQuery != "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				forwardModel(rec, client, p, route, w, r)
			})
		}
	}
	s := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 90 * time.Second}
	go func() { _ = s.Serve(ln) }()
	return &ModelObserver{s, "http://" + ln.Addr().String()}, nil
}
func (m *ModelObserver) Close() error { return m.server.Shutdown(context.Background()) }

type modelMeta struct {
	Thread string `json:"thread_id"`
	Turn   string `json:"turn_id"`
}
type modelRequest struct {
	Model string `json:"model"`
	Tier  string `json:"service_tier"`
	Tools []struct {
		Type string `json:"type"`
	} `json:"tools"`
	Cache struct {
		TTL string `json:"ttl"`
	} `json:"prompt_cache_options"`
	Meta struct {
		Thread string `json:"thread_id"`
		Turn   string `json:"turn_id"`
		Nested string `json:"x-codex-turn-metadata"`
	} `json:"client_metadata"`
}

func requestIdentity(h http.Header, r modelRequest) (string, string, bool) {
	thread, turn := r.Meta.Thread, r.Meta.Turn
	add := func(dst *string, s string) bool {
		if s == "" {
			return true
		}
		if *dst != "" && *dst != s {
			return false
		}
		*dst = s
		return true
	}
	if !add(&thread, h.Get("thread-id")) {
		return "", "", false
	}
	for _, s := range []string{r.Meta.Nested, h.Get("x-codex-turn-metadata")} {
		if s == "" {
			continue
		}
		var m modelMeta
		if json.Unmarshal([]byte(s), &m) != nil || !add(&thread, m.Thread) || !add(&turn, m.Turn) {
			return "", "", false
		}
	}
	return thread, turn, isID(thread) && isID(turn)
}
func isID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}
func forwardModel(rec *Recorder, client *http.Client, p providerRoute, route string, w http.ResponseWriter, r *http.Request) {
	var request modelRequest
	var body io.Reader
	var root, op string
	if route == "/responses" {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 96<<20))
		if err != nil || json.Unmarshal(b, &request) != nil {
			http.Error(w, "invalid model request", 400)
			return
		}
		thread, turn, ok := requestIdentity(r.Header, request)
		if !ok {
			http.Error(w, "model request identity unavailable", 422)
			return
		}
		root = rec.RootFor(thread, turn)
		if parent := r.Header.Get("x-codex-parent-thread-id"); isID(parent) {
			if bound := rec.binding("active", parent); bound != "" && rec.binding("turn", thread+"/"+turn) == "" {
				root = bound
				if err = rec.bind("turn", thread+"/"+turn, root); err != nil {
					http.Error(w, "usage recording unavailable", 503)
					return
				}
			}
			if root == Root(thread, turn) && rec.binding("active", parent) == "" {
				at := nativeTime(nil, turn, true)
				if rec.bind("orphan-child", thread, "1") != nil || rec.bind("turn", thread+"/"+turn, root) != nil ||
					rec.Record(wire.CreditEvent{Kind: wire.ChildStart, Turn: root, AtMs: &at}) != nil {
					http.Error(w, "usage recording unavailable", 503)
					return
				}
			}
		}
		if root != Root(thread, turn) {
			if err := rec.boundChild(root, thread, turn, false); err != nil {
				http.Error(w, "usage recording unavailable", 503)
				return
			}
		}
		op = Hash("model-attempt", uuid.NewString())
		if err = rec.openSource(root, op, "model."+p.name); err != nil {
			http.Error(w, "usage recording unavailable", 503)
			return
		}
		coverage := Hash("model-coverage", thread, turn)
		if err = rec.Open(root, coverage); err != nil {
			http.Error(w, "usage recording unavailable", 503)
			return
		}
		if err = rec.Confirm(root, coverage, coverage, nil); err != nil {
			http.Error(w, "usage recording unavailable", 503)
			return
		}
		body = bytes.NewReader(b)
	}
	upstream, err := http.NewRequestWithContext(r.Context(), r.Method, p.base+route, body)
	if err != nil {
		http.Error(w, "model unavailable", 502)
		return
	}
	upstream.Header = r.Header.Clone()
	for _, h := range []string{"Connection", "Proxy-Authorization", "Proxy-Connection", "Transfer-Encoding", "Accept-Encoding"} {
		upstream.Header.Del(h)
	}
	res, err := client.Do(upstream)
	if err != nil {
		http.Error(w, "model unavailable", 502)
		return
	}
	defer res.Body.Close()
	for k, values := range res.Header {
		if strings.EqualFold(k, "Transfer-Encoding") || strings.EqualFold(k, "Connection") {
			continue
		}
		for _, s := range values {
			w.Header().Add(k, s)
		}
	}
	w.WriteHeader(res.StatusCode)
	if route != "/responses" || res.StatusCode/100 != 2 {
		if root != "" && (res.StatusCode == 400 || res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode == 429) {
			_ = rec.Confirm(root, op, Hash("rejected", op), nil)
		}
		_, _ = io.Copy(w, res.Body)
		return
	}
	o := modelResponseObserver{provider: p.name, request: request, searches: map[string]bool{}}
	mediaType, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		const observeLimit = 96 << 20
		b, e := io.ReadAll(io.LimitReader(res.Body, observeLimit+1))
		if e == nil && len(b) <= observeLimit {
			o.response(b)
		}
		o.recordSearches(rec, root, op)
		if o.complete {
			_ = rec.Confirm(root, op, Hash(p.name, o.id), o.lines)
		}
		if _, err := w.Write(b); err == nil && len(b) > observeLimit {
			_, _ = io.Copy(w, res.Body)
		}
		return
	}
	rd := bufio.NewReaderSize(res.Body, 64<<10)
	var event []byte
	var line []byte
	oversized := false
	for {
		part, e := rd.ReadSlice('\n')
		streamEnded := e != nil && e != bufio.ErrBufferFull
		if !oversized {
			if len(line)+len(part) > 16<<20 {
				oversized = true
				line = nil
				o.invalid = true
			} else {
				line = append(line, part...)
			}
		}
		if e != bufio.ErrBufferFull {
			if !oversized {
				trimmed := bytes.TrimRight(line, "\r\n")
				if len(trimmed) == 0 && !streamEnded {
					if len(event) > 0 {
						o.event(event)
						o.recordSearches(rec, root, op)
						event = nil
					}
				} else if data, ok := bytes.CutPrefix(trimmed, []byte("data:")); ok {
					if len(event)+len(data)+1 <= 16<<20 {
						event = append(event, bytes.TrimPrefix(data, []byte(" "))...)
						event = append(event, '\n')
					} else {
						o.invalid = true
						event = nil
					}
				}
			}
			line = nil
			oversized = false
		}
		// Some streams omit the trailing blank line. Inspect their final frame
		// if complete. A frame cut mid-JSON is itself part of the disconnect.
		if streamEnded && (json.Valid(event) || bytes.Equal(bytes.TrimSpace(event), []byte("[DONE]"))) {
			o.event(event)
			o.recordSearches(rec, root, op)
		}
		if o.complete && !o.recorded && !o.invalid {
			if err := rec.Confirm(root, op, Hash(p.name, o.id), o.lines); err == nil {
				o.recorded = true
			}
		}
		if streamEnded {
			// A 200 Responses event stream can close before its first data event.
			o.recordDisconnect(rec, root, op, e != io.EOF || res.StatusCode == http.StatusOK)
		}
		if len(part) > 0 {
			if _, err := w.Write(part); err != nil {
				if !streamEnded && (r.Context().Err() != nil || errors.Is(err, net.ErrClosed)) {
					o.recordDisconnect(rec, root, op, true)
				}
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if streamEnded {
			return
		}
	}
}

type modelOutput struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status string `json:"status"`
}
type modelResponseObserver struct {
	provider                    string
	request                     modelRequest
	searches                    map[string]bool
	persistedSearches           map[string]bool
	id                          string
	lines                       []wire.CreditLine
	complete, recorded, invalid bool
	sawResponse, sawEnd         bool
}

func (o *modelResponseObserver) recordDisconnect(rec *Recorder, root, op string, transportEvidence bool) {
	if (o.sawResponse || transportEvidence) && !o.sawEnd && !o.invalid && !o.complete {
		_ = rec.Record(wire.CreditEvent{Kind: wire.Waive, Turn: root, Operation: op,
			Version: Version, Basis: strptr("model_stream_disconnected")})
	}
}

func (o *modelResponseObserver) item(item modelOutput) {
	if strings.HasSuffix(item.Type, "_call") {
		switch item.Type {
		case "web_search_call", "function_call", "custom_tool_call", "tool_search_call", "local_shell_call":
		default:
			o.invalid = true
		}
	}
	if item.Type == "web_search_call" {
		if item.ID == "" || (item.Status != "" && item.Status != "completed") {
			return // A search without evidence contributes no fee or pending operation.
		}
		o.searches[item.ID] = true
	}
}
func (o *modelResponseObserver) event(b []byte) {
	if string(bytes.TrimSpace(b)) == "[DONE]" {
		o.sawEnd = true
		return
	}
	var ev struct {
		Type     string          `json:"type"`
		Item     modelOutput     `json:"item"`
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(b, &ev) != nil {
		o.invalid = true
		return
	}
	if strings.HasPrefix(ev.Type, "response.") {
		o.sawResponse = true
	}
	switch ev.Type {
	case "response.output_item.added":
		// An item may be reported in both streamed phases and the terminal list.
		if ev.Item.Type == "web_search_call" && ev.Item.ID != "" {
			if _, seen := o.searches[ev.Item.ID]; !seen {
				o.searches[ev.Item.ID] = false
			}
		}
	case "response.output_item.done":
		o.item(ev.Item)
	case "response.completed", "response.incomplete", "response.failed":
		o.sawEnd = true
		o.response(ev.Response)
	case "response.cancelled", "error":
		o.sawEnd = true
	}
}
func (o *modelResponseObserver) response(b []byte) {
	var v struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Tier  string `json:"service_tier"`
		Cache struct {
			TTL string `json:"ttl"`
		} `json:"prompt_cache_options"`
		Output []modelOutput `json:"output"`
		Usage  struct {
			Input  *int64 `json:"input_tokens"`
			Output *int64 `json:"output_tokens"`
			Detail struct {
				Hit   *int64 `json:"cached_tokens"`
				Write *int64 `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(b, &v) != nil || v.ID == "" || v.Model != o.request.Model {
		return
	}
	for _, item := range v.Output {
		o.item(item)
	}
	if v.Usage.Input == nil || v.Usage.Output == nil {
		return
	}
	in, out := *v.Usage.Input, *v.Usage.Output
	if in < 0 || out < 0 || in > 1_000_000_000 || out > 1_000_000_000 || o.invalid {
		return
	}
	var hit int64
	if v.Usage.Detail.Hit != nil {
		hit = *v.Usage.Detail.Hit
	} else if in != 0 && !(o.provider == "kimi" && v.Usage.Detail.Write != nil && *v.Usage.Detail.Write == in) {
		return
	}
	if hit < 0 || hit > in {
		return
	}
	tier := v.Tier
	if tier == "" {
		tier = o.request.Tier
	}
	if tier == "" || tier == "auto" || tier == "default" {
		tier = "standard"
	}
	var prefix string
	var write int64
	switch v.Model {
	case "MiniMax-M3":
		if o.provider != "minimax" || (tier != "standard" && tier != "priority") {
			return
		}
		size := "small"
		if in > 512_000 { // YiJie's approved upper-tier policy includes the ambiguous interval.
			size = "large"
		}
		prefix = "minimax.m3." + tier + "." + size
	case "MiniMax-M3.1-Flash":
		if o.provider != "minimax" || tier != "standard" {
			return
		}
		prefix = "minimax.flash.standard"
	case "kimi-k3.1-pro", "kimi-k3":
		if o.provider != "kimi" || tier != "standard" {
			return
		}
		prefix = "kimi.k31"
		if v.Model == "kimi-k3" {
			prefix = "kimi.k3"
		}
		if v.Usage.Detail.Write != nil {
			write = *v.Usage.Detail.Write
		} else if in != hit {
			return
		}
		if write < 0 || write > in-hit {
			return
		}
		ttl := v.Cache.TTL
		if ttl == "" {
			ttl = o.request.Cache.TTL
		}
		if ttl == "" {
			ttl = "5m"
		}
		if write > 0 {
			if ttl != "1h" && ttl != "5m" {
				return
			}
			o.lines = append(o.lines, wire.CreditLine{Meter: prefix + ".write_" + ttl, Quantity: write})
		}
	default:
		return
	}
	o.lines = append(o.lines, wire.CreditLine{Meter: prefix + ".input", Quantity: in - hit - write}, wire.CreditLine{Meter: prefix + ".cached", Quantity: hit}, wire.CreditLine{Meter: prefix + ".output", Quantity: out})
	o.id, o.complete = v.ID, true
}

// Persist only positive, individually identifiable hosted tool executions. The
// model receipt can arrive separately or omit the output array altogether.
func (o *modelResponseObserver) recordSearches(r *Recorder, root, attempt string) {
	for id, done := range o.searches {
		if !done || o.persistedSearches[id] {
			continue
		}
		op := Hash("hosted-search-attempt", attempt, id)
		rid := Hash(o.provider, "hosted-search", id)
		if err := r.save(func(tx *bolt.Tx) error {
			if err := enqueue(tx, wire.CreditEvent{Kind: wire.Open, Turn: root, Operation: op, Version: Version}); err != nil {
				return err
			}
			return enqueue(tx, wire.CreditEvent{Kind: wire.Confirm, Turn: root, Operation: op, Receipt: rid, Version: Version, Lines: []wire.CreditLine{{Meter: o.provider + ".hosted_search", Quantity: 1}}})
		}); err == nil {
			if o.persistedSearches == nil {
				o.persistedSearches = make(map[string]bool)
			}
			o.persistedSearches[id] = true
		}
	}
}
