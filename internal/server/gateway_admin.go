package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"account-pool-balancer/internal/config"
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

type gatewayReplayClientKeyMeta struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	Group        string `json:"group"`
	KeyHash      string `json:"keyHash"`
	KeyPrefix    string `json:"keyPrefix"`
	Enabled      bool   `json:"enabled"`
	HasPlaintext bool   `json:"hasPlaintext"`
}

func (s *Server) apiGatewayReplayMeta(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	keys := make([]gatewayReplayClientKeyMeta, 0, len(cfg.ClientKeys))
	for _, k := range cfg.ClientKeys {
		h := strings.ToLower(strings.TrimSpace(k.KeyHash))
		if h == "" && strings.TrimSpace(k.Key) != "" {
			h = config.HashKey(strings.TrimSpace(k.Key))
		}
		if h == "" {
			continue
		}
		keys = append(keys, gatewayReplayClientKeyMeta{
			ID:           k.ID,
			Name:         k.Name,
			Provider:     keyPool(cfg, k),
			Group:        k.Group,
			KeyHash:      h,
			KeyPrefix:    k.KeyPrefix,
			Enabled:      k.Enabled,
			HasPlaintext: strings.TrimSpace(k.Key) != "",
		})
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Provider != keys[j].Provider {
			return keys[i].Provider < keys[j].Provider
		}
		if keys[i].Name != keys[j].Name {
			return keys[i].Name < keys[j].Name
		}
		return keys[i].ID < keys[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":    strings.TrimSpace(s.gatewayControlURL) != "",
		"clientKeys": keys,
	})
}

type gatewayReplayRuleRequest struct {
	OriginalID           string            `json:"originalId,omitempty"`
	PreserveTargetAPIKey *bool             `json:"preserveTargetApiKey,omitempty"`
	ClearTargetAPIKey    bool              `json:"clearTargetApiKey,omitempty"`
	ID                   string            `json:"id"`
	Enabled              bool              `json:"enabled"`
	SourceKeyHashes      []string          `json:"sourceKeyHashes,omitempty"`
	SourceKeys           []string          `json:"sourceKeys,omitempty"`
	SourceClientKeyIDs   []string          `json:"sourceClientKeyIds,omitempty"`
	SourcePaths          []string          `json:"sourcePaths,omitempty"`
	SourceModels         []string          `json:"sourceModels,omitempty"`
	SampleRate           float64           `json:"sampleRate"`
	MaxRPM               int               `json:"maxRpm"`
	MaxConcurrency       int               `json:"maxConcurrency"`
	MaxBodyBytes         int               `json:"maxBodyBytes"`
	TimeoutSec           int               `json:"timeoutSec"`
	Target               string            `json:"target"`
	TargetURL            string            `json:"targetUrl,omitempty"`
	TargetAuthHeader     string            `json:"targetAuthHeader,omitempty"`
	TargetAuthPrefix     *string           `json:"targetAuthPrefix,omitempty"`
	TargetAPIKey         string            `json:"targetApiKey,omitempty"`
	TargetClientKeyID    string            `json:"targetClientKeyId,omitempty"`
	ModelMap             map[string]string `json:"modelMap,omitempty"`
	DefaultTargetModel   string            `json:"defaultTargetModel,omitempty"`
	StripHeaders         []string          `json:"stripHeaders,omitempty"`
	ExtraHeaders         map[string]string `json:"extraHeaders,omitempty"`
}

func (s *Server) apiGatewayReplaySaveRule(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayControlURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gateway mode is not enabled"})
		return
	}
	var req gatewayReplayRuleRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	req.OriginalID = strings.TrimSpace(req.OriginalID)
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "规则 ID 不能为空"})
		return
	}

	cfg := s.cfg.Get()
	byID := make(map[string]config.ClientKey, len(cfg.ClientKeys))
	for _, ck := range cfg.ClientKeys {
		byID[ck.ID] = ck
	}

	seenHashes := make(map[string]struct{}, len(req.SourceKeyHashes)+len(req.SourceClientKeyIDs)+len(req.SourceKeys))
	hashes := make([]string, 0, len(req.SourceKeyHashes)+len(req.SourceClientKeyIDs)+len(req.SourceKeys))
	addHash := func(h string) {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			return
		}
		if _, ok := seenHashes[h]; ok {
			return
		}
		seenHashes[h] = struct{}{}
		hashes = append(hashes, h)
	}
	for _, h := range req.SourceKeyHashes {
		addHash(h)
	}
	for _, id := range req.SourceClientKeyIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		ck, ok := byID[id]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未找到所选源下游密钥: " + id})
			return
		}
		h := strings.TrimSpace(ck.KeyHash)
		if h == "" && strings.TrimSpace(ck.Key) != "" {
			h = config.HashKey(strings.TrimSpace(ck.Key))
		}
		if h == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "所选源下游密钥缺少哈希: " + ck.Name})
			return
		}
		addHash(h)
	}
	for _, raw := range req.SourceKeys {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		addHash(config.HashKey(raw))
	}
	sort.Strings(hashes)

	targetKey := strings.TrimSpace(req.TargetAPIKey)
	if !req.ClearTargetAPIKey && targetKey == "" && strings.TrimSpace(req.TargetClientKeyID) != "" {
		ck, ok := byID[strings.TrimSpace(req.TargetClientKeyID)]
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未找到所选目标下游密钥"})
			return
		}
		if strings.TrimSpace(ck.Key) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "所选目标下游密钥未保存明文，请手动填写目标 API Key"})
			return
		}
		targetKey = strings.TrimSpace(ck.Key)
	}

	preserve := true
	if req.PreserveTargetAPIKey != nil {
		preserve = *req.PreserveTargetAPIKey
	}

	forward := map[string]any{
		"preserveTargetApiKey": preserve,
		"clearTargetApiKey":    req.ClearTargetAPIKey,
		"id":                   req.ID,
		"enabled":              req.Enabled,
		"sourceKeyHashes":      hashes,
		"sourcePaths":          req.SourcePaths,
		"sourceModels":         req.SourceModels,
		"sampleRate":           req.SampleRate,
		"maxRpm":               req.MaxRPM,
		"maxConcurrency":       req.MaxConcurrency,
		"maxBodyBytes":         req.MaxBodyBytes,
		"timeoutSec":           req.TimeoutSec,
		"target":               strings.TrimSpace(req.Target),
		"targetUrl":            strings.TrimSpace(req.TargetURL),
		"targetAuthHeader":     strings.TrimSpace(req.TargetAuthHeader),
		"targetApiKey":         targetKey,
		"modelMap":             req.ModelMap,
		"defaultTargetModel":   strings.TrimSpace(req.DefaultTargetModel),
		"stripHeaders":         req.StripHeaders,
		"extraHeaders":         req.ExtraHeaders,
	}
	if req.OriginalID != "" {
		forward["originalId"] = req.OriginalID
	}
	if req.TargetAuthPrefix != nil {
		forward["targetAuthPrefix"] = *req.TargetAuthPrefix
	}
	payload, err := json.Marshal(forward)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	code, raw, err := s.gatewayRequest(r.Context(), http.MethodPost, "/_gateway/replay/rules", payload)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func (s *Server) apiGatewayReplayToggleRule(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayControlURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gateway mode is not enabled"})
		return
	}
	var req struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	payload, _ := json.Marshal(req)
	code, raw, err := s.gatewayRequest(r.Context(), http.MethodPost, "/_gateway/replay/rules/toggle", payload)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func (s *Server) apiGatewayReplayDeleteRule(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(s.gatewayControlURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gateway mode is not enabled"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	payload, _ := json.Marshal(req)
	code, raw, err := s.gatewayRequest(r.Context(), http.MethodPost, "/_gateway/replay/rules/delete", payload)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}
