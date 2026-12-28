package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// WorkBuddy (Tencent CodeBuddy / WorkBuddy desktop) support.
//
// The WorkBuddy desktop client ships a CodeBuddy CLI bundle. It accepts the
// same stream-json / ACP protocol as the codebuddy backend, but requires
// CODEBUDDY_FORCE_LITE_WB_BUNDLE=1 and reads its login from
// CODEBUDDY_AUTH_FILE_PATH. The platform owns that login file:
//
//	POST {base}/v2/plugin/auth/state?platform=workbuddy -> state + authUrl
//	GET  {base}/v2/plugin/auth/token?state=...         -> access/refresh token
//	GET  {base}/v2/plugin/account                      -> account profile (uid)
//
// The token is stored in the plain JSON shape CodeBuddy CLI's auth storage
// expects, so tasks launched through the wrapper and the quota prober share
// the same account. Points balance comes from WorkBuddy's official billing
// endpoint; it is account-wide (all clients/devices), so it stays separate
// from this runtime's task activity usage.

const (
	workBuddyBaseURL          = "https://www.codebuddy.cn"
	workBuddyChatBaseURL      = "https://copilot.tencent.com"
	workBuddyOAuthTimeout     = 600 * time.Second
	workBuddyHTTPTimeout      = 25 * time.Second
	workBuddyUserAgentVersion = "5.13.2"
	workBuddyAttributionName  = "WorkBuddy"
)

var errWorkBuddyNotLoggedIn = errors.New("workbuddy account not logged in")

// WorkBuddyAuthFilePath is the platform-managed auth file consumed by the
// WorkBuddy CLI wrapper through CODEBUDDY_AUTH_FILE_PATH.
func WorkBuddyAuthFilePath() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_WORKBUDDY_AUTH_FILE")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".multica", "workbuddy-auth.json")
}

func workBuddyConfigDir() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_WORKBUDDY_CONFIG_DIR")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".workbuddy")
}

// WorkBuddyCredentialConfigured reports whether a saved platform login exists.
func WorkBuddyCredentialConfigured() bool {
	cred, err := loadWorkBuddyCredential()
	if err != nil {
		return false
	}
	return cred.AccessToken != "" || cred.RefreshToken != ""
}

// WorkBuddyCredentialInfo mirrors DoubaoQuotaCredentialInfo for account cards.
func WorkBuddyCredentialInfo() (bool, time.Time) {
	path := WorkBuddyAuthFilePath()
	if path == "" {
		return false, time.Time{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, time.Time{}
	}
	cred, err := loadWorkBuddyCredential()
	if err != nil || (cred.AccessToken == "" && cred.RefreshToken == "") {
		return false, time.Time{}
	}
	savedAt := info.ModTime().UTC()
	if !cred.SavedAt.IsZero() {
		savedAt = cred.SavedAt.UTC()
	}
	return true, savedAt
}

type workbuddyStoredAuth struct {
	AccessToken      string `json:"accessToken"`
	ExpiresIn        int64  `json:"expiresIn,omitempty"`
	ExpiresAt        int64  `json:"expiresAt"`
	RefreshToken     string `json:"refreshToken"`
	RefreshExpiresIn int64  `json:"refreshExpiresIn,omitempty"`
	RefreshExpiresAt int64  `json:"refreshExpiresAt"`
	TokenType        string `json:"tokenType"`
	Scope            string `json:"scope"`
	Domain           string `json:"domain,omitempty"`
	LastRefreshTime  int64  `json:"lastRefreshTime,omitempty"`
}

type workbuddyStoredFile struct {
	Auth     workbuddyStoredAuth    `json:"auth"`
	Account  map[string]any         `json:"account"`
	Accounts []map[string]any       `json:"accounts,omitempty"`
	SavedAt  time.Time              `json:"savedAt,omitempty"`
	Extra    map[string]interface{} `json:"-"` // not serialized; reserved
}

type workbuddyCredential struct {
	AccessToken      string
	RefreshToken     string
	ExpiresAt        time.Time
	RefreshExpiresAt time.Time
	Domain           string
	UID              string
	Nickname         string
	Uin              string
	EnterpriseID     string
	SavedAt          time.Time
	Account          map[string]any
	AuthFile         workbuddyStoredFile
}

func (c *workbuddyCredential) expired(now time.Time) bool {
	if c.ExpiresAt.IsZero() {
		return false
	}
	return !c.ExpiresAt.After(now.Add(30 * time.Second))
}

func (c *workbuddyCredential) refreshExpired(now time.Time) bool {
	if c.RefreshExpiresAt.IsZero() {
		return false
	}
	return !c.RefreshExpiresAt.After(now)
}

func loadWorkBuddyCredential() (*workbuddyCredential, error) {
	path := WorkBuddyAuthFilePath()
	if path == "" {
		return nil, errWorkBuddyNotLoggedIn
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errWorkBuddyNotLoggedIn
		}
		return nil, err
	}
	var stored workbuddyStoredFile
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("decode workbuddy auth: %w", err)
	}
	cred := &workbuddyCredential{
		AccessToken:      strings.TrimSpace(stored.Auth.AccessToken),
		RefreshToken:     strings.TrimSpace(stored.Auth.RefreshToken),
		Domain:           strings.TrimSpace(stored.Auth.Domain),
		Account:          stored.Account,
		AuthFile:         stored,
		SavedAt:          stored.SavedAt,
		ExpiresAt:        msToTime(stored.Auth.ExpiresAt),
		RefreshExpiresAt: msToTime(stored.Auth.RefreshExpiresAt),
	}
	if cred.Account != nil {
		cred.UID = firstNonEmptyString(cred.Account, "uid", "Uid", "userId", "UserID")
		cred.Nickname = firstNonEmptyString(cred.Account, "nickname", "NickName", "screenName", "ScreenName", "preferred_username")
		cred.Uin = firstNonEmptyString(cred.Account, "uin", "Uin")
		cred.EnterpriseID = firstNonEmptyString(cred.Account, "enterpriseId", "EnterpriseId", "enterprise_id", "tenantId")
	}
	return cred, nil
}

func msToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	if ms < 1e11 { // seconds, normalize
		ms *= 1000
	}
	return time.UnixMilli(ms).UTC()
}

func nowMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func saveWorkBuddyCredential(cred *workbuddyCredential) error {
	path := WorkBuddyAuthFilePath()
	if path == "" {
		return errors.New("cannot locate workbuddy auth file directory")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	now := time.Now().UTC()
	account := cred.Account
	if account == nil {
		account = map[string]any{}
	}
	if cred.UID != "" {
		account["uid"] = cred.UID
	}
	if cred.Nickname != "" {
		account["nickname"] = cred.Nickname
	}
	if cred.Uin != "" {
		account["uin"] = cred.Uin
	}
	if cred.EnterpriseID != "" {
		account["enterpriseId"] = cred.EnterpriseID
		account["type"] = "ultimate"
	} else if _, ok := account["type"]; !ok {
		account["type"] = "personal"
	}
	account["lastLogin"] = true
	cred.Account = account
	authFile := cred.AuthFile
	authFile.Auth = workbuddyStoredAuth{
		AccessToken:      cred.AccessToken,
		ExpiresIn:        secondsUntil(cred.ExpiresAt, now),
		ExpiresAt:        nowMillis(cred.ExpiresAt),
		RefreshToken:     cred.RefreshToken,
		RefreshExpiresIn: secondsUntil(cred.RefreshExpiresAt, now),
		RefreshExpiresAt: nowMillis(cred.RefreshExpiresAt),
		TokenType:        "Bearer",
		Scope:            "",
		Domain:           cred.Domain,
		LastRefreshTime:  now.UnixMilli(),
	}
	authFile.Account = account
	authFile.Accounts = []map[string]any{account}
	authFile.SavedAt = now
	cred.AuthFile = authFile
	cred.SavedAt = now

	payload, err := json.MarshalIndent(authFile, "", "  ")
	if err != nil {
		return err
	}
	temp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if err := os.WriteFile(temp, payload, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		// Windows cannot always replace in one step.
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return err
		}
		if renameErr := os.Rename(temp, path); renameErr != nil {
			return renameErr
		}
	}
	return nil
}

func secondsUntil(t, now time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	sec := int64(t.Sub(now).Seconds())
	if sec < 0 {
		return 0
	}
	return sec
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch t := v.(type) {
			case string:
				if strings.TrimSpace(t) != "" {
					return strings.TrimSpace(t)
				}
			case float64:
				if t != 0 {
					return strconv.FormatInt(int64(t), 10)
				}
			case json.Number:
				if t.String() != "" && t.String() != "0" {
					return t.String()
				}
			}
		}
	}
	return ""
}

func wbString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	return firstNonEmptyString(m, keys...)
}

func wbFloat(m map[string]any, keys ...string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return 0, false
			}
			return n, true
		case float32:
			return float64(n), true
		case int:
			return float64(n), true
		case int64:
			return float64(n), true
		case json.Number:
			f, err := n.Float64()
			if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f, true
			}
		case string:
			s := strings.TrimSpace(n)
			if s == "" {
				return 0, false
			}
			f, err := strconv.ParseFloat(s, 64)
			if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f, true
			}
		}
	}
	return 0, false
}

func wbMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func wbDecodeObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func wbEnvelopeData(doc map[string]any) map[string]any {
	if doc == nil {
		return nil
	}
	if d := wbMap(doc["data"]); d != nil {
		return d
	}
	if d := wbMap(doc["Data"]); d != nil {
		return d
	}
	return doc
}

func wbCode(doc map[string]any) (int, bool) {
	if v, ok := wbFloat(doc, "code", "Code"); ok {
		return int(v), true
	}
	return 0, false
}

func wbMessage(doc map[string]any) string {
	return wbString(doc, "msg", "Msg", "message", "Message", "displayTips")
}

func wbHTTPClient() *http.Client {
	return &http.Client{Timeout: workBuddyHTTPTimeout}
}

func wbJSONRequest(ctx context.Context, method, endpoint string, headers map[string]string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := wbHTTPClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

type WorkBuddyOAuthSession struct {
	State   string
	AuthURL string
}

// StartWorkBuddyOAuth creates a WorkBuddy web-login state and returns the page
// the user opens to scan/confirm. Mirrors dsh-connect-workbuddy's oauthStart.
func StartWorkBuddyOAuth(ctx context.Context) (*WorkBuddyOAuthSession, error) {
	endpoint := workBuddyBaseURL + "/v2/plugin/auth/state?platform=workbuddy"
	headers := map[string]string{
		"Accept":       "application/json",
		"Content-Type": "application/json",
	}
	raw, status, err := wbJSONRequest(ctx, http.MethodPost, endpoint, headers, map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("workbuddy login service unreachable: %w", err)
	}
	doc, err := wbDecodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("workbuddy login service returned non-JSON (http %d)", status)
	}
	if code, has := wbCode(doc); has && code != 0 && code != 200 {
		return nil, fmt.Errorf("workbuddy login start failed: code=%d %s", code, wbMessage(doc))
	}
	data := wbEnvelopeData(doc)
	state := wbString(data, "state", "State")
	if state == "" {
		return nil, fmt.Errorf("workbuddy login service did not issue a state (http %d)", status)
	}
	authURL := wbString(data, "authUrl", "auth_url", "url", "Url")
	if authURL == "" {
		authURL = workBuddyBaseURL + "/login?state=" + url.QueryEscape(state)
	}
	return &WorkBuddyOAuthSession{State: state, AuthURL: authURL}, nil
}

// WorkBuddyOAuthToken is the token payload returned by auth/token.
type WorkBuddyOAuthToken struct {
	AccessToken      string
	RefreshToken     string
	Domain           string
	ExpiresAt        time.Time
	RefreshExpiresAt time.Time
}

// PollWorkBuddyOAuthToken polls once. A nil token with nil error means the
// user has not completed the login yet.
func PollWorkBuddyOAuthToken(ctx context.Context, state string) (*WorkBuddyOAuthToken, error) {
	if strings.TrimSpace(state) == "" {
		return nil, errors.New("missing workbuddy login state")
	}
	endpoint := workBuddyBaseURL + "/v2/plugin/auth/token?state=" + url.QueryEscape(state)
	raw, _, err := wbJSONRequest(ctx, http.MethodGet, endpoint, map[string]string{"Accept": "application/json"}, nil)
	if err != nil {
		// A transport blip is not a dead login; the caller's deadline ends it.
		return nil, nil
	}
	doc, err := wbDecodeObject(raw)
	if err != nil {
		return nil, nil
	}
	code, hasCode := wbCode(doc)
	if hasCode && code != 0 && code != 200 {
		return nil, nil
	}
	data := wbEnvelopeData(doc)
	accessToken := wbString(data, "accessToken", "access_token", "AccessToken")
	if accessToken == "" {
		return nil, nil
	}
	expiresAt := workBuddyTokenExpiry(data, "expiresAt", "expires_at", "ExpiresAt", "expiresIn", "expires_in", "ExpiresIn", accessToken)
	refreshExpiresAt := workBuddyTokenExpiry(data, "refreshExpiresAt", "refresh_expires_at", "RefreshExpiresAt", "refreshExpiresIn", "refresh_expires_in", "RefreshExpiresIn", "")
	return &WorkBuddyOAuthToken{
		AccessToken:      accessToken,
		RefreshToken:     wbString(data, "refreshToken", "refresh_token", "RefreshToken"),
		Domain:           wbString(data, "domain", "Domain"),
		ExpiresAt:        expiresAt,
		RefreshExpiresAt: refreshExpiresAt,
	}, nil
}

func workBuddyTokenExpiry(data map[string]any, absKeys ...string) time.Time {
	// Called with a 6-element slice: absKeys[0:3] are absolute, [3:5] are
	// relative seconds, [6] is jwt fallback.
	if len(absKeys) < 6 {
		return time.Time{}
	}
	if v, ok := wbFloat(data, absKeys[0], absKeys[1], absKeys[2]); ok && v > 0 {
		return normalizeEpoch(v)
	}
	if v, ok := wbFloat(data, absKeys[3], absKeys[4], absKeys[5]); ok && v > 0 {
		return time.Now().UTC().Add(time.Duration(v * float64(time.Second)))
	}
	jwt := ""
	if len(absKeys) >= 7 {
		jwt = absKeys[6]
	}
	if jwt != "" {
		if exp := jwtExpiry(jwt); !exp.IsZero() {
			return exp
		}
	}
	// Access tokens without an explicit lifetime are treated as usable for one
	// hour; a refresh token exists for the normal renewal path.
	return time.Now().UTC().Add(time.Hour)
}

func normalizeEpoch(v float64) time.Time {
	if v > 1e12 {
		return time.UnixMilli(int64(v)).UTC()
	}
	if v > 1e9 {
		return time.Unix(int64(v), 0).UTC()
	}
	// Some endpoints return a relative duration under an absolute-looking key.
	return time.Now().UTC().Add(time.Duration(v * float64(time.Second)))
}

func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(decoded, &claims); err != nil {
		return nil
	}
	return claims
}

func jwtExpiry(token string) time.Time {
	claims := jwtClaims(token)
	if claims == nil {
		return time.Time{}
	}
	if v, ok := claims["exp"].(float64); ok && v > 0 {
		return normalizeEpoch(v)
	}
	return time.Time{}
}

func workBuddyBearerHeaders(cred *workbuddyCredential) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + cred.AccessToken,
		"Accept":        "application/json",
	}
	if cred.Domain != "" {
		h["X-Domain"] = cred.Domain
	}
	return h
}

// CompleteWorkBuddyOAuth resolves the account profile for a fresh token and
// persists the CLI-compatible auth file. Saving is atomic.
func CompleteWorkBuddyOAuth(ctx context.Context, tok *WorkBuddyOAuthToken) error {
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return errors.New("workbuddy login returned no access token")
	}
	cred := &workbuddyCredential{
		AccessToken:      tok.AccessToken,
		RefreshToken:     tok.RefreshToken,
		Domain:           tok.Domain,
		ExpiresAt:        tok.ExpiresAt,
		RefreshExpiresAt: tok.RefreshExpiresAt,
		Account:          map[string]any{},
	}
	profile, _ := fetchWorkBuddyAccount(ctx, cred)
	if profile != nil {
		cred.Account = profile
	}
	jwt := jwtClaims(cred.AccessToken)
	uid := wbString(profile, "uid", "Uid", "userId", "UserID", "sub")
	if uid == "" && jwt != nil {
		uid = wbString(jwt, "sub", "Sub", "uid", "Uid")
	}
	cred.UID = uid
	cred.Nickname = wbString(profile, "nickname", "NickName", "screenName", "ScreenName", "preferred_username")
	if cred.Nickname == "" && jwt != nil {
		cred.Nickname = wbString(jwt, "nickname", "NickName", "preferred_username", "preferredUsername")
	}
	cred.Uin = wbString(profile, "uin", "Uin")
	if cred.Uin == "" && jwt != nil {
		cred.Uin = wbString(jwt, "uin", "Uin")
	}
	cred.EnterpriseID = wbString(profile, "enterpriseId", "EnterpriseId", "enterprise_id", "tenantId", "TenantId")
	if cred.UID == "" {
		return errors.New("无法识别这个 WorkBuddy 账号：上游没有返回账号资料，登录令牌里也没有可用的身份信息，请稍后重新登录")
	}
	return saveWorkBuddyCredential(cred)
}

func fetchWorkBuddyAccount(ctx context.Context, cred *workbuddyCredential) (map[string]any, error) {
	headers := workBuddyBearerHeaders(cred)
	for _, path := range []string{"/v2/plugin/account", "/v2/plugin/login/account"} {
		raw, status, err := wbJSONRequest(ctx, http.MethodGet, workBuddyBaseURL+path, headers, nil)
		if err != nil || status < 200 || status >= 300 {
			continue
		}
		doc, err := wbDecodeObject(raw)
		if err != nil {
			continue
		}
		candidate := wbEnvelopeData(doc)
		if wbString(candidate, "uid", "Uid", "userId", "UserID") != "" {
			return candidate, nil
		}
		if nested := wbMap(candidate["account"]); nested != nil && wbString(nested, "uid", "Uid", "userId", "UserID") != "" {
			return nested, nil
		}
	}
	return nil, errors.New("workbuddy account profile unavailable")
}

func refreshWorkBuddyCredential(ctx context.Context, cred *workbuddyCredential) error {
	if cred.RefreshToken == "" {
		return errWorkBuddyNotLoggedIn
	}
	if cred.refreshExpired(time.Now()) {
		return errWorkBuddyNotLoggedIn
	}
	origin := workBuddyBaseURL
	if cred.Domain != "" && strings.Contains(strings.ToLower(cred.Domain), "workbuddy") {
		// Global accounts use a different host in DSH; this deployment signs
		// in through the CN console, so keep CN host and let the domain header
		// carry the tenant/region hint.
		origin = workBuddyBaseURL
	}
	headers := map[string]string{
		"Accept":                "application/json, text/plain, */*",
		"X-Requested-With":      "XMLHttpRequest",
		"Origin":                origin,
		"Referer":               origin + "/",
		"User-Agent":            "CLI/2.63.2 CodeBuddy/2.63.2",
		"X-Refresh-Token":       cred.RefreshToken,
		"X-Auth-Refresh-Source": "workbuddy",
	}
	if cred.EnterpriseID != "" {
		headers["X-Enterprise-Id"] = cred.EnterpriseID
	}
	raw, status, err := wbJSONRequest(ctx, http.MethodPost, workBuddyChatBaseURL+"/v2/plugin/auth/token/refresh", headers, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("workbuddy token refresh failed: http %d", status)
	}
	doc, err := wbDecodeObject(raw)
	if err != nil {
		return err
	}
	if code, has := wbCode(doc); has && code != 0 && code != 200 {
		return fmt.Errorf("workbuddy token refresh failed: code=%d %s", code, wbMessage(doc))
	}
	data := wbEnvelopeData(doc)
	accessToken := wbString(data, "accessToken", "access_token", "AccessToken")
	if accessToken == "" {
		return errors.New("workbuddy token refresh returned no accessToken")
	}
	cred.AccessToken = accessToken
	if rt := wbString(data, "refreshToken", "refresh_token", "RefreshToken"); rt != "" {
		cred.RefreshToken = rt
	}
	if domain := wbString(data, "domain", "Domain"); domain != "" {
		cred.Domain = domain
	}
	now := time.Now().UTC()
	if v, ok := wbFloat(data, "expiresIn", "expires_in", "ExpiresIn"); ok && v > 0 {
		cred.ExpiresAt = now.Add(time.Duration(v * float64(time.Second)))
	} else if v, ok := wbFloat(data, "expiresAt", "expires_at", "ExpiresAt"); ok && v > 0 {
		cred.ExpiresAt = normalizeEpoch(v)
	} else if exp := jwtExpiry(accessToken); !exp.IsZero() {
		cred.ExpiresAt = exp
	} else {
		cred.ExpiresAt = now.Add(time.Hour)
	}
	if v, ok := wbFloat(data, "refreshExpiresIn", "refresh_expires_in", "RefreshExpiresIn"); ok && v > 0 {
		cred.RefreshExpiresAt = now.Add(time.Duration(v * float64(time.Second)))
	} else if v, ok := wbFloat(data, "refreshExpiresAt", "refresh_expires_at", "RefreshExpiresAt"); ok && v > 0 {
		cred.RefreshExpiresAt = normalizeEpoch(v)
	}
	return saveWorkBuddyCredential(cred)
}

func ensureWorkBuddyCredential(ctx context.Context) (*workbuddyCredential, error) {
	cred, err := loadWorkBuddyCredential()
	if err != nil {
		return nil, err
	}
	if cred.AccessToken == "" && cred.RefreshToken == "" {
		return nil, errWorkBuddyNotLoggedIn
	}
	if cred.UID == "" {
		if profile, _ := fetchWorkBuddyAccount(ctx, cred); profile != nil {
			cred.Account = profile
			cred.UID = wbString(profile, "uid", "Uid", "userId", "UserID")
			cred.Nickname = wbString(profile, "nickname", "NickName", "screenName", "ScreenName")
			cred.Uin = wbString(profile, "uin", "Uin")
			cred.EnterpriseID = wbString(profile, "enterpriseId", "EnterpriseId", "tenant_id")
		}
	}
	if cred.AccessToken == "" || cred.expired(time.Now()) {
		if err := refreshWorkBuddyCredential(ctx, cred); err != nil {
			return nil, err
		}
	}
	return cred, nil
}

// WorkBuddyCreditPackage mirrors one credit-unit package from billing.
type WorkBuddyCreditPackage struct {
	PackageName string     `json:"package_name"`
	Remain      float64    `json:"remain"`
	Size        float64    `json:"size"`
	Monthly     bool       `json:"monthly"`
	RefreshAt   *time.Time `json:"refresh_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// WorkBuddyCredits is the account-wide points balance. It is not tied to this
// runtime's tasks; the runtime page shows it as official account credits.
type WorkBuddyCredits struct {
	Total         float64                  `json:"total"`
	TotalSize     float64                  `json:"total_size"`
	Enterprise    bool                     `json:"enterprise,omitempty"`
	Packages      []WorkBuddyCreditPackage `json:"packages"`
	NearestExpiry *time.Time               `json:"nearest_expiry,omitempty"`
}

func workBuddyBillingHeaders(cred *workbuddyCredential) map[string]string {
	headers := map[string]string{
		"Authorization":       "Bearer " + cred.AccessToken,
		"Accept":              "application/json",
		"Content-Type":        "application/json",
		"User-Agent":          "WorkBuddy/" + workBuddyUserAgentVersion,
		"X-Requested-With":    "XMLHttpRequest",
		"X-CodeBuddy-Request": "1",
		"Accept-Language":     "zh-CN",
		"Origin":              workBuddyBaseURL,
		"Referer":             workBuddyBaseURL + "/",
		"X-Agent-Purpose":     "conversation",
		"X-IDE-Name":          workBuddyAttributionName,
		"X-IDE-Type":          workBuddyAttributionName,
		"X-IDE-Version":       workBuddyUserAgentVersion,
		"X-Product":           workBuddyAttributionName,
	}
	if cred.UID != "" {
		headers["X-User-Id"] = cred.UID
	}
	if cred.EnterpriseID != "" {
		headers["X-Enterprise-Id"] = cred.EnterpriseID
		headers["X-Tenant-Id"] = cred.EnterpriseID
	}
	if cred.Domain != "" {
		headers["X-Domain"] = cred.Domain
	}
	return headers
}

func workBuddyBillingEnvelope(raw []byte, status int) (map[string]any, error) {
	doc, err := wbDecodeObject(raw)
	if err != nil {
		return nil, fmt.Errorf("workbuddy billing non-JSON (http %d)", status)
	}
	if code, has := wbCode(doc); has && code != 0 && code != 200 {
		return nil, fmt.Errorf("workbuddy billing error: code=%d %s", code, wbMessage(doc))
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("workbuddy billing failed: http %d", status)
	}
	return doc, nil
}

func workBuddyParseBillingTime(v any) *time.Time {
	switch t := v.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
			if parsed, err := time.ParseInLocation(layout, s, time.Local); err == nil {
				u := parsed.UTC()
				return &u
			}
		}
	case float64:
		if t > 0 {
			u := normalizeEpoch(t)
			return &u
		}
	case json.Number:
		if f, err := t.Float64(); err == nil && f > 0 {
			u := normalizeEpoch(f)
			return &u
		}
	}
	return nil
}

func fetchWorkBuddyCredits(ctx context.Context, cred *workbuddyCredential) (*WorkBuddyCredits, error) {
	headers := workBuddyBillingHeaders(cred)
	if cred.EnterpriseID != "" {
		raw, status, err := wbJSONRequest(ctx, http.MethodPost, workBuddyBaseURL+"/billing/meter/get-enterprise-user-usage", headers, map[string]any{})
		if err != nil {
			return nil, err
		}
		doc, err := workBuddyBillingEnvelope(raw, status)
		if err != nil {
			return nil, err
		}
		wrapper := wbEnvelopeData(doc)
		inner := wbMap(wrapper["Data"])
		if inner == nil {
			inner = wrapper
		}
		limit, okLimit := wbFloat(inner, "limitNum", "LimitNum")
		used, okUsed := wbFloat(inner, "credit", "Credit")
		if !okLimit || !okUsed {
			return nil, errors.New("workbuddy enterprise credit response has no readable balance")
		}
		remain := math.Max(0, limit-used)
		refreshAt := workBuddyParseBillingTime(firstAny(inner, "cycleResetTime", "CycleResetTime"))
		pkg := WorkBuddyCreditPackage{
			PackageName: "企业积分",
			Remain:      remain,
			Size:        limit,
			Monthly:     true,
			RefreshAt:   refreshAt,
		}
		return &WorkBuddyCredits{
			Total:      remain,
			TotalSize:  limit,
			Enterprise: true,
			Packages:   []WorkBuddyCreditPackage{pkg},
		}, nil
	}

	now := time.Now()
	body := map[string]any{
		"PageNumber":               1,
		"PageSize":                 100,
		"ProductCode":              "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": now.Format("2006-01-02 15:04:05"),
		"PackageEndTimeRangeEnd":   now.AddDate(101, 0, 0).Format("2006-01-02 15:04:05"),
	}
	raw, status, err := wbJSONRequest(ctx, http.MethodPost, workBuddyBaseURL+"/v2/billing/meter/get-user-resource", headers, body)
	if err != nil {
		return nil, err
	}
	doc, err := workBuddyBillingEnvelope(raw, status)
	if err != nil {
		return nil, err
	}
	wrapper := wbEnvelopeData(doc)
	response := wbMap(wrapper["Response"])
	if response == nil {
		response = wrapper
	}
	data := wbMap(response["Data"])
	if data == nil {
		data = response
	}
	accounts, _ := data["Accounts"].([]any)
	return parseWorkBuddyCredits(accounts, now), nil
}

// parseWorkBuddyCredits turns the billing package rows into the account-wide
// remaining balance and the capacity total.
//
// The total is intentionally based on each package's natural validity window
// (CycleEndTime), not on ExpiredTime: WorkBuddy rewrites ExpiredTime to the
// moment a package is fully consumed. If an exhausted package were dropped
// from the total immediately, consuming a package would make "积分总额度"
// shrink in the middle of the day. Keeping its size until its natural cycle
// ends makes the total stable after that day's packages arrive, while only
// CapacityRemain contributes to the remaining balance.
func parseWorkBuddyCredits(accounts []any, now time.Time) *WorkBuddyCredits {
	nowMs := now.UnixMilli()
	credits := &WorkBuddyCredits{Packages: []WorkBuddyCreditPackage{}}
	for _, rawAccount := range accounts {
		account := wbMap(rawAccount)
		if account == nil {
			continue
		}
		unitRaw, hasUnit := account["CapacityUnit"].(string)
		unit := strings.ToLower(strings.TrimSpace(unitRaw))
		hasUnit = hasUnit && strings.TrimSpace(unitRaw) != ""
		isCreditsUnit := unit == "credits" || unit == "credit"
		subProduct := strings.ToLower(strings.TrimSpace(wbString(account, "SubProductCode", "subProductCode")))
		isResourcePoints := strings.Contains(subProduct, "resource_points")
		if hasUnit {
			if !isCreditsUnit {
				continue
			}
		} else if isResourcePoints {
			continue
		}
		precise := func(keys ...string) float64 {
			for _, k := range keys {
				if v, ok := account[k+"Precise"]; ok {
					if f, ok := wbFloat(map[string]any{"v": v}, "v"); ok {
						return f
					}
				}
			}
			for _, k := range keys {
				if f, ok := wbFloat(account, k); ok {
					return f
				}
			}
			return 0
		}
		monthly := false
		if ct, ok := wbFloat(account, "CapacityType", "capacityType"); ok {
			monthly = int(ct) == 4
		}
		size := precise("CycleCapacitySize", "CapacitySize")
		remain := precise("CapacityRemain")
		if remain < 0 {
			remain = 0
		}
		cycleEnd := workBuddyParseBillingTime(firstAny(account, "CycleEndTime", "cycleEndTime"))
		var expiresAt *time.Time
		var refreshAt *time.Time
		if monthly {
			if cycleEnd != nil {
				next := cycleEnd.Add(time.Second)
				refreshAt = &next
			}
		} else {
			expiresAt = workBuddyParseBillingTime(firstAny(account, "ExpiredTime", "expiredTime"))
			if expiresAt == nil {
				expiresAt = cycleEnd
			}
		}

		// Natural validity is the package's billing cycle. ExpiredTime on a
		// non-monthly row is rewritten when the user exhausts it, so it only
		// suppresses the remaining balance; the granted size stays in the
		// day's total until the natural cycle ends.
		naturalEnd := cycleEnd
		if naturalEnd == nil {
			naturalEnd = expiresAt
		}
		if naturalEnd != nil && naturalEnd.UnixMilli() <= nowMs {
			continue
		}
		if expiresAt != nil && expiresAt.UnixMilli() <= nowMs {
			remain = 0
		}

		name := wbString(account, "PackageName", "packageName")
		if name == "" {
			name = "(未命名套餐)"
		}
		credits.Packages = append(credits.Packages, WorkBuddyCreditPackage{
			PackageName: name,
			Remain:      remain,
			Size:        size,
			Monthly:     monthly,
			RefreshAt:   refreshAt,
			ExpiresAt:   expiresAt,
		})
		if size > 0 {
			credits.TotalSize += size
		} else {
			credits.TotalSize += remain
		}
		credits.Total += remain
		if expiresAt != nil && !monthly && remain > 0 {
			if credits.NearestExpiry == nil || expiresAt.Before(*credits.NearestExpiry) {
				credits.NearestExpiry = expiresAt
			}
		}
	}
	return credits
}

func firstAny(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

// probeWorkBuddyRateLimits reads the account-wide points balance and maps it
// to the same snapshot shape Doubao's points card uses.
func probeWorkBuddyRateLimits(ctx context.Context, _ Command) (*RateLimitSnapshot, error) {
	cred, err := ensureWorkBuddyCredential(ctx)
	if err != nil {
		if errors.Is(err, errWorkBuddyNotLoggedIn) {
			return nil, nil
		}
		return nil, err
	}
	credits, err := fetchWorkBuddyCredits(ctx, cred)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	windows := make([]RateLimitWindow, 0, 1)
	detail := fmt.Sprintf("剩余 %s / %s", formatWorkBuddyAmount(credits.Total), formatWorkBuddyAmount(credits.TotalSize))
	usedPercent := 0.0
	if credits.TotalSize > 0 {
		usedPercent = (credits.TotalSize - credits.Total) / credits.TotalSize * 100
	}
	windows = append(windows, RateLimitWindow{
		Kind:        RateLimitWindowOther,
		Label:       "模型积分",
		UsedPercent: clampPercent(usedPercent),
		Detail:      detail,
		Status:      RateLimitStatusAllowed,
	})
	accountCredits := &RateLimitAccountCredits{
		Provider:   "workbuddy",
		Total:      credits.Total,
		TotalSize:  credits.TotalSize,
		Used:       math.Max(0, credits.TotalSize-credits.Total),
		Currency:   "credits",
		UpdatedAt:  now,
		Enterprise: credits.Enterprise,
	}
	for _, pkg := range credits.Packages {
		accountCredits.Packages = append(accountCredits.Packages, RateLimitCreditPackage{
			Name:      pkg.PackageName,
			Remain:    pkg.Remain,
			Size:      pkg.Size,
			Monthly:   pkg.Monthly,
			RefreshAt: pkg.RefreshAt,
			ExpiresAt: pkg.ExpiresAt,
		})
	}
	if credits.NearestExpiry != nil {
		accountCredits.NearestExpiry = credits.NearestExpiry
	}
	return &RateLimitSnapshot{
		Status:         RateLimitStatusAllowed,
		Windows:        windows,
		AccountCredits: accountCredits,
		ObservedAt:     now,
	}, nil
}

func formatWorkBuddyAmount(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	rounded := math.Round(v*100) / 100
	if math.Abs(rounded-math.Round(rounded)) < 1e-9 {
		return strconv.FormatInt(int64(math.Round(rounded)), 10)
	}
	return strconv.FormatFloat(rounded, 'f', 2, 64)
}
