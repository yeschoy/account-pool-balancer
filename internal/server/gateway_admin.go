package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type slotInfoResponse struct {
	OK             bool   `json:"ok"`
	Slot           string `json:"slot"`
	Revision       string `json:"revision"`
	Standby        bool   `json:"standby"`
	StartedAt      string `json:"started_at"`
	UptimeSec      int64  `json:"uptime_sec"`
	ConfigRevision int64  `json:"config_revision"`
	Accounts       int    `json:"accounts"`
}

func (s *Server) gatewayToken() string {
	path := strings.TrimSpace(s.gatewayTokenFile)
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (s *Server) authorizeInternalGateway(r *http.Request) bool {
	tok := s.gatewayToken()
	if tok == "" {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if len(got) != len(tok) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(tok)) == 1
}

func (s *Server) registerInternalGateway(mux *http.ServeMux) {
	mux.HandleFunc("GET /_internal/slot-info", s.handleInternalSlotInfo)
	mux.HandleFunc("POST /_internal/handoff", s.handleInternalHandoff)
}

func (s *Server) handleInternalSlotInfo(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayTokenFile) == "" {
		http.NotFound(w, r)
		return
	}
	if !s.authorizeInternalGateway(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	cfg := s.cfg.Get()
	writeJSON(w, http.StatusOK, slotInfoResponse{
		OK:             true,
		Slot:           s.slot,
		Revision:       s.revision,
		Standby:        s.IsStandby(),
		StartedAt:      s.started.UTC().Format(time.RFC3339),
		UptimeSec:      int64(time.Since(s.started).Seconds()),
		ConfigRevision: cfg.Revision,
		Accounts:       len(cfg.Accounts),
	})
}

func (s *Server) handleInternalHandoff(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayTokenFile) == "" {
		http.NotFound(w, r)
		return
	}
	if !s.authorizeInternalGateway(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	switch strings.ToLower(strings.TrimSpace(req.Mode)) {
	case "standby":
		if err := s.BeginHandoff(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "standby", "standby": s.IsStandby()})
	case "active":
		if err := s.PromoteFromStandby(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "active", "standby": s.IsStandby()})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode must be 'standby' or 'active'"})
	}
}

func (s *Server) gatewayRequest(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	base := strings.TrimRight(strings.TrimSpace(s.gatewayControlURL), "/")
	if base == "" {
		return http.StatusNotFound, nil, http.ErrMissingFile
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok := s.gatewayToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, out, nil
}

func (s *Server) apiGatewayStatus(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayControlURL) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	code, raw, err := s.gatewayRequest(r.Context(), http.MethodGet, "/_gateway/status", nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"enabled": true, "error": err.Error()})
		return
	}
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"enabled": true, "error": strings.TrimSpace(string(raw))})
		return
	}
	var gwStatus json.RawMessage = raw
	var replayRules json.RawMessage
	if rc, rraw, rerr := s.gatewayRequest(r.Context(), http.MethodGet, "/_gateway/replay/rules", nil); rerr == nil && rc == http.StatusOK {
		replayRules = rraw
	}
	resp := map[string]any{
		"enabled":      true,
		"current_slot": s.slot,
		"revision":     s.revision,
		"gateway":      gwStatus,
	}
	if len(replayRules) > 0 {
		resp["replay"] = replayRules
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) apiGatewaySwitch(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayControlURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gateway mode is not enabled"})
		return
	}
	var req struct {
		Slot string `json:"slot"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	slot := strings.ToLower(strings.TrimSpace(req.Slot))
	if slot != "blue" && slot != "green" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "slot must be 'blue' or 'green'"})
		return
	}
	payload, _ := json.Marshal(map[string]any{"slot": slot})
	code, raw, err := s.gatewayRequest(r.Context(), http.MethodPost, "/_gateway/switch", payload)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func (s *Server) apiGatewayAutoFailover(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayControlURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gateway mode is not enabled"})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	payload, _ := json.Marshal(map[string]any{"enabled": req.Enabled})
	code, raw, err := s.gatewayRequest(r.Context(), http.MethodPost, "/_gateway/auto-failover", payload)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func (s *Server) apiGatewayReplayAction(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(s.gatewayControlURL) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gateway mode is not enabled"})
			return
		}
		code, raw, err := s.gatewayRequest(r.Context(), http.MethodPost, path, nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write(raw)
	}
}
