package handler

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentsecret"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const openAICompatibleFamily = "openai_compatible"

// RuntimeProfileBYOKResponse is the write-only-safe public view of a BYOK
// profile. It deliberately carries only key presence and the last four
// characters; the sealed key never leaves the server except on the daemon-token
// endpoint consumed by the daemon that must call the provider.
type RuntimeProfileBYOKResponse struct {
	CapabilityLevel string   `json:"capability_level"`
	BaseURL         string   `json:"base_url"`
	HasAPIKey       bool     `json:"has_api_key"`
	APIKeyLast4     string   `json:"api_key_last4"`
	DefaultModel    string   `json:"default_model"`
	ModelAllowlist  []string `json:"model_allowlist"`
	MaxOutputTokens int      `json:"max_output_tokens"`
	TimeoutSec      int      `json:"timeout_sec"`
	AllowPrivate    bool     `json:"allow_private"`
	// P0 capability contract, explicit so callers never infer resumability or
	// MCP support from a generic runtime.
	Resumable bool   `json:"resumable"`
	MCP       bool   `json:"mcp"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

func decodeBYOKAllowlist(raw []byte) []string {
	out := []string{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func byokPublicResponse(b db.RuntimeProfileBYOK) *RuntimeProfileBYOKResponse {
	return &RuntimeProfileBYOKResponse{
		CapabilityLevel: b.CapabilityLevel,
		BaseURL:         b.BaseUrl,
		HasAPIKey:       len(b.ApiKeySealed) > 0,
		APIKeyLast4:     b.ApiKeyLast4,
		DefaultModel:    b.DefaultModel,
		ModelAllowlist:  decodeBYOKAllowlist(b.ModelAllowlist),
		MaxOutputTokens: int(b.MaxOutputTokens),
		TimeoutSec:      int(b.TimeoutSec),
		AllowPrivate:    b.AllowPrivate,
		Resumable:       false,
		MCP:             false,
		UpdatedAt:       timestampToString(b.UpdatedAt),
	}
}

func normalizeBYOKConfig(baseURL, defaultModel, level string, allowlist []string, maxTokens, timeoutSec int, allowPrivate bool) (base, model, capLevel string, cleanAllow []string, maxTok, timeout int, err error) {
	base = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", "", "", nil, 0, 0, errors.New("base_url is required for openai_compatible runtime")
	}
	u, parseErr := url.Parse(base)
	if parseErr != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", "", "", nil, 0, 0, errors.New("base_url must be a valid https URL")
	}
	if u.User != nil {
		return "", "", "", nil, 0, 0, errors.New("base_url must not contain user info")
	}
	if strings.TrimSpace(u.RawQuery) != "" || strings.TrimSpace(u.Fragment) != "" {
		return "", "", "", nil, 0, 0, errors.New("base_url must not contain query or fragment")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "metadata.google.internal" || host == "metadata" || host == "instance-data" || host == "169.254.169.254" || host == "100.100.100.200" || host == "fd00:ec2::254" {
		return "", "", "", nil, 0, 0, errors.New("base_url must not target a metadata endpoint")
	}
	model = strings.TrimSpace(defaultModel)
	if model == "" {
		return "", "", "", nil, 0, 0, errors.New("default_model is required for openai_compatible runtime")
	}
	capLevel = strings.ToUpper(strings.TrimSpace(level))
	if capLevel == "" {
		capLevel = "L1"
	}
	if capLevel != "L0" && capLevel != "L1" {
		return "", "", "", nil, 0, 0, errors.New("capability_level must be L0 or L1")
	}
	seen := map[string]struct{}{}
	cleanAllow = make([]string, 0, len(allowlist)+1)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || strings.ContainsAny(v, "\x00\r\n") {
			return
		}
		if _, ok := seen[v]; ok {
			return
		}
		seen[v] = struct{}{}
		cleanAllow = append(cleanAllow, v)
	}
	for _, m := range allowlist {
		add(m)
	}
	if len(cleanAllow) > 0 {
		add(model)
	}
	if len(cleanAllow) > 100 {
		return "", "", "", nil, 0, 0, errors.New("model_allowlist supports at most 100 models")
	}
	maxTok = maxTokens
	if maxTok == 0 {
		maxTok = 4096
	}
	if maxTok < 1 || maxTok > 131072 {
		return "", "", "", nil, 0, 0, errors.New("max_output_tokens must be between 1 and 131072")
	}
	timeout = timeoutSec
	if timeout == 0 {
		timeout = 600
	}
	if timeout < 5 || timeout > 86400 {
		return "", "", "", nil, 0, 0, errors.New("timeout_sec must be between 5 and 86400")
	}
	return base, model, capLevel, cleanAllow, maxTok, timeout, nil
}

func validateBYOKAPIKey(key string) (string, string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", "", errors.New("api_key is required for openai_compatible runtime")
	}
	if len(key) < 8 || len(key) > 4096 {
		return "", "", errors.New("api_key has an invalid length")
	}
	if strings.ContainsAny(key, "\x00\r\n") {
		return "", "", errors.New("api_key contains invalid characters")
	}
	last4 := key
	if len(last4) > 4 {
		last4 = last4[len(last4)-4:]
	}
	return key, last4, nil
}

// byokSecretsCodec prefers the platform data-key codec. Local single-node
// deployments without KMS can set MULTICA_BYOK_ENCRYPTION_KEY; it is expanded
// through SHA-256 with a domain prefix and used as a static agentsecret codec,
// so the API key still never lands in the database as plaintext.
func (h *Handler) byokSecretsCodec() (*agentsecret.Codec, error) {
	if h.AgentSecrets != nil && h.AgentSecrets.WritesSealed() {
		return h.AgentSecrets, nil
	}
	raw := strings.TrimSpace(os.Getenv("MULTICA_BYOK_ENCRYPTION_KEY"))
	if raw == "" {
		return nil, errors.New("api key encryption is not configured (configure data encryption keys or MULTICA_BYOK_ENCRYPTION_KEY)")
	}
	sum := sha256.Sum256([]byte("multica-byok-v1:" + raw))
	return agentsecret.NewStaticCodec(map[uint32][]byte{1: sum[:]}, true)
}

func (h *Handler) sealRuntimeProfileAPIKey(wsUUID pgtype.UUID, key string) ([]byte, error) {
	codec, err := h.byokSecretsCodec()
	if err != nil {
		return nil, err
	}
	return codec.Seal(agentsecret.FieldRuntimeProfileAPIKey, wsUUID, []byte(key))
}

func (h *Handler) openRuntimeProfileAPIKey(wsUUID pgtype.UUID, sealed []byte) (string, error) {
	codec, err := h.byokSecretsCodec()
	if err != nil {
		return "", err
	}
	plain, err := codec.Open(agentsecret.FieldRuntimeProfileAPIKey, wsUUID, sealed)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (h *Handler) runtimeProfileResponseWithBYOK(r *http.Request, p db.RuntimeProfile) RuntimeProfileResponse {
	resp := runtimeProfileToResponse(p)
	if p.ProtocolFamily != openAICompatibleFamily && p.RuntimeType != openAICompatibleFamily {
		return resp
	}
	b, err := h.Queries.GetRuntimeProfileBYOK(r.Context(), db.GetRuntimeProfileBYOKParams{
		ProfileID:   p.ID,
		WorkspaceID: p.WorkspaceID,
	})
	if err == nil {
		resp.BYOK = byokPublicResponse(b)
	}
	return resp
}

type daemonRuntimeProfileBYOKResponse struct {
	ProfileID      string                      `json:"profile_id"`
	WorkspaceID    string                      `json:"workspace_id"`
	DisplayName    string                      `json:"display_name"`
	ProtocolFamily string                      `json:"protocol_family"`
	RuntimeType    string                      `json:"runtime_type"`
	Enabled        bool                        `json:"enabled"`
	APIKey         string                      `json:"api_key"`
	BYOK           *RuntimeProfileBYOKResponse `json:"byok"`
}

// DaemonGetRuntimeProfileBYOK is the only endpoint that returns the decrypted
// BYOK key. It sits behind DaemonAuth, requires the profile to belong to the
// calling daemon's workspace and machine binding, and is called by the daemon
// on registration/refresh (so key rotation takes effect without a restart).
func (h *Handler) DaemonGetRuntimeProfileBYOK(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
	if !h.requireDaemonWorkspaceAccess(w, r, workspaceID) {
		return
	}
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	profileUUID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "profileId"), "profile id")
	if !ok {
		return
	}
	daemonID := strings.TrimSpace(r.URL.Query().Get("daemon_id"))
	if tokenDaemonID := middleware.DaemonIDFromContext(r.Context()); tokenDaemonID != "" {
		if daemonID != "" && daemonID != tokenDaemonID {
			writeError(w, http.StatusForbidden, "daemon identity mismatch")
			return
		}
		daemonID = tokenDaemonID
	}
	profile, err := h.Queries.GetRuntimeProfileForWorkspace(r.Context(), db.GetRuntimeProfileForWorkspaceParams{
		ID:          profileUUID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "runtime profile not found")
		return
	}
	if !profile.Enabled {
		writeError(w, http.StatusNotFound, "runtime profile is disabled")
		return
	}
	if profile.DaemonID.Valid && daemonID != "" && profile.DaemonID.String != daemonID {
		writeError(w, http.StatusNotFound, "runtime profile is bound to another machine")
		return
	}
	if profile.ProtocolFamily != openAICompatibleFamily && profile.RuntimeType != openAICompatibleFamily {
		writeError(w, http.StatusBadRequest, "runtime profile is not an openai_compatible BYOK profile")
		return
	}
	byok, err := h.Queries.GetRuntimeProfileBYOK(r.Context(), db.GetRuntimeProfileBYOKParams{
		ProfileID:   profile.ID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		writeError(w, http.StatusNotFound, "BYOK configuration not found")
		return
	}
	plain, err := h.openRuntimeProfileAPIKey(wsUUID, byok.ApiKeySealed)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to decrypt runtime api key")
		return
	}
	writeJSON(w, http.StatusOK, daemonRuntimeProfileBYOKResponse{
		ProfileID:      uuidToString(profile.ID),
		WorkspaceID:    workspaceID,
		DisplayName:    profile.DisplayName,
		ProtocolFamily: profile.ProtocolFamily,
		RuntimeType:    profile.RuntimeType,
		Enabled:        profile.Enabled,
		APIKey:         plain,
		BYOK:           byokPublicResponse(byok),
	})
}

// handleBYOKCreate validates and seals the BYOK payload for a new profile.
func (h *Handler) handleBYOKCreate(w http.ResponseWriter, r *http.Request, req createRuntimeProfileRequest, wsUUID, profileID pgtype.UUID) (db.RuntimeProfileBYOK, bool) {
	base, model, level, allow, maxTok, timeout, err := normalizeBYOKConfig(req.BaseURL, req.DefaultModel, req.CapabilityLevel, req.ModelAllowlist, req.MaxOutputTokens, req.TimeoutSec, req.AllowPrivate)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return db.RuntimeProfileBYOK{}, false
	}
	key, last4, err := validateBYOKAPIKey(req.APIKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return db.RuntimeProfileBYOK{}, false
	}
	sealed, err := h.sealRuntimeProfileAPIKey(wsUUID, key)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return db.RuntimeProfileBYOK{}, false
	}
	allowRaw, _ := json.Marshal(allow)
	out, err := h.Queries.UpsertRuntimeProfileBYOK(r.Context(), db.UpsertRuntimeProfileBYOKParams{
		ProfileID:       profileID,
		WorkspaceID:     wsUUID,
		BaseUrl:         base,
		ApiKeySealed:    sealed,
		ApiKeyLast4:     last4,
		DefaultModel:    model,
		ModelAllowlist:  allowRaw,
		MaxOutputTokens: int32(maxTok),
		TimeoutSec:      int32(timeout),
		CapabilityLevel: level,
		AllowPrivate:    req.AllowPrivate,
	})
	if err != nil {
		return db.RuntimeProfileBYOK{}, false
	}
	return out, true
}

// handleBYOKUpdate validates an update. A base_url change requires a newly
// supplied API key: otherwise an operator could repoint the endpoint and make
// the daemon send an existing stored key to a new host.
func (h *Handler) handleBYOKUpdate(w http.ResponseWriter, r *http.Request, req updateRuntimeProfileRequest, wsUUID, profileID pgtype.UUID) (db.RuntimeProfileBYOK, bool) {
	existing, err := h.Queries.GetRuntimeProfileBYOK(r.Context(), db.GetRuntimeProfileBYOKParams{ProfileID: profileID, WorkspaceID: wsUUID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "BYOK configuration is missing for this profile")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to load BYOK configuration")
		}
		return db.RuntimeProfileBYOK{}, false
	}
	baseURL := existing.BaseUrl
	if req.BaseURL != nil {
		baseURL = *req.BaseURL
	}
	model := existing.DefaultModel
	if req.DefaultModel != nil {
		model = *req.DefaultModel
	}
	level := existing.CapabilityLevel
	if req.CapabilityLevel != nil {
		level = *req.CapabilityLevel
	}
	allow := decodeBYOKAllowlist(existing.ModelAllowlist)
	if req.ModelAllowlist != nil {
		allow = *req.ModelAllowlist
	}
	maxTok := int(existing.MaxOutputTokens)
	if req.MaxOutputTokens != nil {
		maxTok = *req.MaxOutputTokens
	}
	timeout := int(existing.TimeoutSec)
	if req.TimeoutSec != nil {
		timeout = *req.TimeoutSec
	}
	allowPrivate := existing.AllowPrivate
	if req.AllowPrivate != nil {
		allowPrivate = *req.AllowPrivate
	}
	base, model, level, allow, maxTok, timeout, err := normalizeBYOKConfig(baseURL, model, level, allow, maxTok, timeout, allowPrivate)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return db.RuntimeProfileBYOK{}, false
	}
	baseChanged := strings.TrimRight(strings.TrimSpace(base), "/") != strings.TrimRight(strings.TrimSpace(existing.BaseUrl), "/")
	sealed := existing.ApiKeySealed
	last4 := existing.ApiKeyLast4
	if req.APIKey != nil {
		key, newLast4, err := validateBYOKAPIKey(*req.APIKey)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return db.RuntimeProfileBYOK{}, false
		}
		sealed, err = h.sealRuntimeProfileAPIKey(wsUUID, key)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return db.RuntimeProfileBYOK{}, false
		}
		last4 = newLast4
	} else if baseChanged {
		writeError(w, http.StatusBadRequest, "base_url change requires api_key to be re-entered")
		return db.RuntimeProfileBYOK{}, false
	}
	allowRaw, _ := json.Marshal(allow)
	out, err := h.Queries.UpsertRuntimeProfileBYOK(r.Context(), db.UpsertRuntimeProfileBYOKParams{
		ProfileID:       profileID,
		WorkspaceID:     wsUUID,
		BaseUrl:         base,
		ApiKeySealed:    sealed,
		ApiKeyLast4:     last4,
		DefaultModel:    model,
		ModelAllowlist:  allowRaw,
		MaxOutputTokens: int32(maxTok),
		TimeoutSec:      int32(timeout),
		CapabilityLevel: level,
		AllowPrivate:    allowPrivate,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update BYOK configuration")
		return db.RuntimeProfileBYOK{}, false
	}
	return out, true
}
