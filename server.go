package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxBodyBytes = 64 << 20

var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Proxy-Connection":    true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

type Server struct {
	pool *Pool
}

func NewServer(pool *Pool) *Server { return &Server{pool: pool} }

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/proxies", s.handleAddProxies)
	mux.HandleFunc("POST /api/proxies/clear", s.handleClearProxies)
	mux.HandleFunc("POST /api/prune", s.handlePrune)
	mux.HandleFunc("DELETE /api/proxies/{id}", s.handleDeleteProxy)
	mux.HandleFunc("POST /api/check", s.handleCheck)
	mux.HandleFunc("POST /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/tor/rotate", s.handleTorRotate)
	mux.HandleFunc("POST /api/local/reset", s.handleLocalReset)
	mux.HandleFunc("POST /api/keys", s.handleAddKey)
	mux.HandleFunc("DELETE /api/keys/{id}", s.handleDeleteKey)
	mux.HandleFunc("POST /api/keys/{id}/toggle", s.handleToggleKey)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "unknown admin endpoint")
	})
	mux.HandleFunc("/", s.handleRoot)
	return withCORS(mux)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// ---------- admin API ----------

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.pool.Snapshot())
}

type addProxiesReq struct {
	Text string `json:"text"`
}

func (s *Server) handleAddProxies(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var req addProxiesReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	text := strings.ReplaceAll(req.Text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	// Accept comma/semicolon separated input as well.
	text = strings.NewReplacer(",", "\n", ";", "\n").Replace(text)
	lines := strings.Split(text, "\n")
	added, dup, invalid := s.pool.AddProxies(lines)
	started := false
	if added > 0 {
		started = s.pool.StartCheck()
		s.pool.SaveNow()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"added":        added,
		"duplicate":    dup,
		"invalid":      invalid,
		"checkStarted": started,
	})
}

func (s *Server) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.pool.DeleteProxy(id) {
		writeError(w, http.StatusNotFound, "proxy not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleClearProxies(w http.ResponseWriter, r *http.Request) {
	n := s.pool.ClearProxies()
	writeJSON(w, http.StatusOK, map[string]any{"removed": n})
}

func (s *Server) handlePrune(w http.ResponseWriter, r *http.Request) {
	n := s.pool.PruneDead()
	writeJSON(w, http.StatusOK, map[string]any{"removed": n})
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	started := s.pool.StartCheck()
	writeJSON(w, http.StatusOK, map[string]any{"started": started})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	cur := s.pool.Snapshot().Settings
	if err := json.Unmarshal(raw, &cur); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	next, err := s.pool.PatchSettings(func(st *Settings) { *st = cur })
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": next})
}

func (s *Server) handleTorRotate(w http.ResponseWriter, r *http.Request) {
	if err := s.pool.RotateTorNow(); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLocalReset(w http.ResponseWriter, r *http.Request) {
	s.pool.ResetLocalCooldown()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- API keys ----------

type addKeyReq struct {
	Name string `json:"name"`
}

func (s *Server) handleAddKey(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req addKeyReq
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
	}
	k, err := s.pool.AddAPIKey(req.Name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.pool.SaveNow()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": k})
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.pool.DeleteAPIKey(id) {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": id})
}

func (s *Server) handleToggleKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	k, ok := s.pool.ToggleAPIKey(id)
	if !ok {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": k})
}

// ---------- web UI / API proxy ----------

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/", "/index.html":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
		return
	case "/favicon.ico":
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.handleProxy(w, r)
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	if s.pool.RequireAPIKey() {
		token := clientToken(r)
		if !s.pool.Authenticate(token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kiloproxy"`)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"API key không hợp lệ hoặc bị thiếu. Tạo key trong web UI rồi gửi header Authorization: Bearer <key>.","type":"invalid_request_error","code":"invalid_api_key"}}`))
			return
		}
	}
	if s.handleModels(w, r) {
		return
	}

	s.pool.beginRequest()
	defer s.pool.endRequest()

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read request body: "+err.Error())
		return
	}
	if len(body) > maxBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body is too large")
		return
	}
	body, modelAlias := rewriteRequestModel(body)

	ctx := r.Context()
	target := s.pool.upstreamTarget(r.URL.RequestURI())
	maxAttempts := s.pool.maxAttempts()
	torRetryLimit := s.pool.torRetries()

	tried := make(map[string]bool)
	torTries := 0
	lastWas429 := false

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return
		}
		allowTor := torTries < torRetryLimit
		eg, ok := s.pool.pickEgress(tried, allowTor && s.pool.torEnabled())
		if !ok {
			break
		}
		if attempt > 0 {
			s.pool.noteRetry()
		}

		req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
		if err != nil {
			writeError(w, http.StatusBadGateway, "cannot build upstream request: "+err.Error())
			return
		}
		copyRequestHeaders(req, r)
		if key := s.pool.upstreamKey(); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}

		cl, err := s.pool.clientForEgress(eg)
		if err != nil {
			// Egress cannot be built (bad proxy URL, Tor disabled...).
			s.pool.AddLog("error", fmt.Sprintf("Egress %s không dùng được: %v", eg.Label, err))
			s.pool.reportTransportError(eg, err)
			tried[eg.Key()] = true
			continue
		}

		resp, err := cl.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.pool.reportTransportError(eg, scrubURLError(err))
			switch eg.Kind {
			case "tor":
				torTries++
				if torTries >= torRetryLimit {
					tried[eg.Key()] = true
				}
			default:
				tried[eg.Key()] = true
			}
			continue
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			_, _ = io.CopyN(io.Discard, resp.Body, 4096)
			resp.Body.Close()
			lastWas429 = true
			s.pool.report429(eg)
			if eg.Kind == "tor" {
				torTries++
				if torTries >= torRetryLimit {
					tried[eg.Key()] = true
				}
			} else {
				tried[eg.Key()] = true
			}
			continue
		}

		s.pool.reportSuccess(eg)
		writeUpstreamResponse(w, resp, eg, modelAlias)
		return
	}

	if ctx.Err() != nil {
		return
	}
	if lastWas429 {
		w.Header().Set("Retry-After", "5")
		w.Header().Set("X-Kilo-Proxy-Egress", "none")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"All egress routes are rate limited (429). Try again later.","type":"rate_limit_error","code":"rate_limited"}}`))
		return
	}
	w.Header().Set("X-Kilo-Proxy-Egress", "none")
	writeError(w, http.StatusServiceUnavailable, "no egress route could reach the upstream API")
}

// noteRetry increments the retry counter without holding the request lock long.
func (p *Pool) noteRetry() {
	p.mu.Lock()
	p.state.Stats.Retries++
	p.mu.Unlock()
}

// clientToken extracts the router API key from common client headers.
func clientToken(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("Authorization")); v != "" {
		if parts := strings.SplitN(v, " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			return strings.TrimSpace(parts[1])
		}
		if !strings.Contains(v, " ") {
			return v
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Api-Key")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("Api-Key")); v != "" {
		return v
	}
	return ""
}

func copyRequestHeaders(dst, src *http.Request) {
	for k, vv := range src.Header {
		ck := http.CanonicalHeaderKey(k)
		if hopByHopHeaders[ck] || ck == "Host" || ck == "Content-Length" || ck == "Accept-Encoding" || ck == "X-Api-Key" || ck == "Api-Key" {
			continue
		}
		for _, v := range vv {
			dst.Header.Add(ck, v)
		}
	}
	dst.Header.Set("Accept-Encoding", "identity")
	if dst.Header.Get("User-Agent") == "" {
		dst.Header.Set("User-Agent", "kiloproxy/1.0")
	}
}

func writeUpstreamResponse(w http.ResponseWriter, resp *http.Response, eg egress, modelAlias string) {
	defer resp.Body.Close()
	h := w.Header()
	for k, vv := range resp.Header {
		ck := http.CanonicalHeaderKey(k)
		if hopByHopHeaders[ck] || ck == "Content-Length" {
			continue
		}
		for _, v := range vv {
			h.Add(ck, v)
		}
	}
	h.Set("X-Kilo-Proxy-Egress", eg.Label)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))

	if strings.Contains(ct, "event-stream") {
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		if modelAlias == "" {
			copyFlush(w, flusher, resp.Body)
			return
		}
		br := bufio.NewReaderSize(resp.Body, 32*1024)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				out := rewriteSSELine(line, upstreamModel, modelAlias)
				if _, werr := w.Write(out); werr != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				return
			}
		}
	}

	// Non-streaming JSON response for an aliased model: rewrite the model field
	// back to the alias the client requested.
	if modelAlias != "" && resp.StatusCode == http.StatusOK && strings.Contains(ct, "json") {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(raw)
			return
		}
		raw = rewriteModelField(raw, upstreamModel, modelAlias)
		h.Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	// Byte-for-byte passthrough.
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		h.Set("Content-Length", cl)
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	copyFlush(w, flusher, resp.Body)
}

func copyFlush(w http.ResponseWriter, flusher http.Flusher, r io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

func scrubURLError(err error) error {
	if err == nil {
		return nil
	}
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		// Keep the full chain available for logs; nothing secret is included.
		return err
	}
	return err
}

var _ = time.Second
