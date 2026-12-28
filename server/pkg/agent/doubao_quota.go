package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Doubao has no read-only quota command in its CLI. Its desktop/web app reads
// the subscription quota from the same account endpoint:
//
//	POST /alice/commerce/sale/subscription/quota/summary/?<web query>
//	body: {"product_line":"membership"}
//
// The browser sign-in is captured once by tools/doubao-quota-login.mjs (a
// dedicated Edge/Chrome profile driven over CDP), sealed with Windows DPAPI, and
// paired with the official page's request fingerprint. This prober only reads
// those two local files and sends one read-only quota request — it never drives
// the browser, never starts a chat turn, and never reads the desktop client's
// locked cookie database.

const (
	doubaoQuotaEndpoint = "https://www.doubao.com/alice/commerce/sale/subscription/quota/summary/"
	// Official quota-balance-detail page statistics: trailing 30-day daily
	// points consumption plus a summary total. Read-only, same web session.
	doubaoUsageStatisticsEndpoint = "https://www.doubao.com/alice/commerce/usage/statistics/"
	doubaoQuotaTimeout            = 15 * time.Second

	doubaoDefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36 SamanthaDoubao/2.31.4"
	doubaoDefaultReferer   = "chrome://doubao-chat/"
	doubaoDefaultSecCHUA   = `"Chromium";v="147", "Not.A/Brand";v="8"`
)

var (
	errDoubaoQuotaNotLoggedIn = errors.New("doubao quota browser login not found")
	doubaoCoreAuthCookies     = []string{"sessionid", "sessionid_ss", "sid_tt", "uid_tt"}
)

// Same non-secret web identity shape the reference implementation uses when no
// browser fingerprint has been captured yet. The login helper writes the better,
// page-captured fingerprint next to the sealed credential.
var doubaoDefaultQuery = map[string]string{
	"aid":                    "582478",
	"real_aid":               "582478",
	"version_code":           "20800",
	"pc_version":             "2.31.4",
	"device_id":              "2697515174213273",
	"tea_uuid":               "2697515174213273",
	"web_id":                 "7677868049198630415",
	"fp":                     "verify_2697515174213273",
	"chromium_version":       "147.0.7727.149",
	"runtime_version":        "3.39.0",
	"channel":                "win",
	"language":               "zh",
	"region":                 "CN",
	"sys_region":             "CN",
	"tz_name":                "Asia/Shanghai",
	"pkg_type":               "release_version",
	"client_platform":        "pc_client",
	"device_platform":        "web",
	"doubao_device_platform": "desktop",
	"web_platform":           "desktop",
	"samantha_web":           "1",
	"use-olympus-account":    "1",
}

type doubaoStoredCredentials struct {
	SavedAt int64      `json:"savedAt,omitempty"`
	Source  string     `json:"source,omitempty"`
	Header  string     `json:"header"`
	Pairs   [][]string `json:"pairs"`
}

type doubaoBrowserFingerprint struct {
	UserAgent string            `json:"userAgent"`
	Referer   string            `json:"referer"`
	SecCHUA   string            `json:"secChUa,omitempty"`
	Query     map[string]string `json:"query"`
}

func doubaoQuotaCredentialPath() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_DOUBAO_QUOTA_CREDENTIALS")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".multica", "doubao-quota-browser.dpapi")
}

func doubaoQuotaFingerprintPath() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_DOUBAO_QUOTA_FINGERPRINT")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".multica", "doubao-quota-browser-fingerprint.json")
}

// DoubaoQuotaLoginStatePath is the machine-readable progress file written by
// tools/doubao-quota-login.mjs and read by the agent account settings UI.
func DoubaoQuotaLoginStatePath() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_DOUBAO_LOGIN_STATE_FILE")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".multica", "doubao-quota-login-state.json")
}

// DoubaoQuotaCredentialInfo reports whether the sealed browser session exists.
// It only stats the file; no credential is unsealed or returned to the UI.
func DoubaoQuotaCredentialInfo() (bool, time.Time) {
	path := doubaoQuotaCredentialPath()
	if path == "" {
		return false, time.Time{}
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false, time.Time{}
	}
	return true, info.ModTime().UTC()
}

// loadDoubaoQuotaCredentials unseals the browser session and returns the ready
// Cookie header plus individual pairs (for msToken query renewal).
func loadDoubaoQuotaCredentials() (string, map[string]string, error) {
	path := doubaoQuotaCredentialPath()
	if path == "" {
		return "", nil, errDoubaoQuotaNotLoggedIn
	}
	sealed, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, errDoubaoQuotaNotLoggedIn
		}
		return "", nil, fmt.Errorf("read doubao quota credential: %w", err)
	}
	if runtime.GOOS != "windows" {
		return "", nil, errDoubaoQuotaNotLoggedIn
	}
	plain, err := doubaoDPAPIUnprotect(sealed)
	if err != nil {
		return "", nil, fmt.Errorf("decrypt doubao quota credential: %w", err)
	}
	var stored doubaoStoredCredentials
	if err := json.Unmarshal(plain, &stored); err != nil {
		return "", nil, fmt.Errorf("decode doubao quota credential: %w", err)
	}
	pairs := make(map[string]string, len(stored.Pairs))
	var ordered []string
	for _, entry := range stored.Pairs {
		if len(entry) != 2 || strings.TrimSpace(entry[0]) == "" || entry[1] == "" {
			continue
		}
		name := strings.TrimSpace(entry[0])
		if _, exists := pairs[name]; !exists {
			ordered = append(ordered, name)
		}
		pairs[name] = entry[1]
	}
	if len(pairs) == 0 && strings.TrimSpace(stored.Header) != "" {
		for _, part := range strings.Split(stored.Header, ";") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) != 2 || kv[0] == "" || kv[1] == "" {
				continue
			}
			if _, exists := pairs[kv[0]]; !exists {
				ordered = append(ordered, kv[0])
			}
			pairs[kv[0]] = kv[1]
		}
	}
	for _, name := range doubaoCoreAuthCookies {
		if strings.TrimSpace(pairs[name]) == "" {
			return "", nil, fmt.Errorf("doubao browser login incomplete: missing %s", name)
		}
	}
	header := strings.TrimSpace(stored.Header)
	if header == "" {
		parts := make([]string, 0, len(ordered))
		for _, name := range ordered {
			parts = append(parts, name+"="+pairs[name])
		}
		header = strings.Join(parts, "; ")
	}
	return header, pairs, nil
}

// loadDoubaoQuotaFingerprint is best-effort: a missing or malformed file just
// falls back to the built-in desktop identity, exactly like the reference.
func loadDoubaoQuotaFingerprint() *doubaoBrowserFingerprint {
	path := doubaoQuotaFingerprintPath()
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var fp doubaoBrowserFingerprint
	if err := json.Unmarshal(raw, &fp); err != nil {
		return nil
	}
	if strings.TrimSpace(fp.UserAgent) == "" || strings.TrimSpace(fp.Referer) == "" {
		return nil
	}
	if fp.Query == nil {
		fp.Query = map[string]string{}
	}
	return &fp
}

func doubaoQueryValue(fp *doubaoBrowserFingerprint, key string) string {
	if fp != nil && strings.TrimSpace(fp.Query[key]) != "" {
		return fp.Query[key]
	}
	return doubaoDefaultQuery[key]
}

func newDoubaoUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]), hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16]))
}

func newDoubaoFlowTrace() string {
	var a, b [16]byte
	if _, err := rand.Read(a[:]); err != nil {
		return "offline-" + strconv.FormatInt(time.Now().UnixNano(), 10) + "-01"
	}
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString(a[:]) + "-01"
	}
	return hex.EncodeToString(a[:]) + "-" + hex.EncodeToString(b[:]) + "-01"
}

func buildDoubaoQuotaURL(msToken string, fp *doubaoBrowserFingerprint) string {
	return buildDoubaoCommerceURL(doubaoQuotaEndpoint, msToken, fp)
}

func buildDoubaoCommerceURL(endpoint, msToken string, fp *doubaoBrowserFingerprint) string {
	keys := make([]string, 0, len(doubaoDefaultQuery))
	if fp != nil && len(fp.Query) > 0 {
		for k := range fp.Query {
			keys = append(keys, k)
		}
	} else {
		for k := range doubaoDefaultQuery {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	values := url.Values{}
	for _, k := range keys {
		if v := doubaoQueryValue(fp, k); strings.TrimSpace(v) != "" {
			values.Set(k, v)
		}
	}
	values.Set("web_tab_id", newDoubaoUUID())
	if strings.TrimSpace(msToken) != "" {
		values.Set("msToken", msToken)
	}
	return endpoint + "?" + values.Encode()
}

func fetchDoubaoQuota(ctx context.Context, cookieHeader string, pairs map[string]string, fp *doubaoBrowserFingerprint) ([]byte, error) {
	return fetchDoubaoCommerce(ctx, doubaoQuotaEndpoint, `{"product_line":"membership"}`, cookieHeader, pairs, fp)
}

func fetchDoubaoUsageStatistics(ctx context.Context, cookieHeader string, pairs map[string]string, fp *doubaoBrowserFingerprint) ([]byte, error) {
	return fetchDoubaoCommerce(ctx, doubaoUsageStatisticsEndpoint, `{}`, cookieHeader, pairs, fp)
}

func fetchDoubaoCommerce(ctx context.Context, endpoint, requestBody, cookieHeader string, pairs map[string]string, fp *doubaoBrowserFingerprint) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, doubaoQuotaTimeout)
	defer cancel()
	client := &http.Client{
		Timeout:   doubaoQuotaTimeout,
		Transport: &http.Transport{Proxy: nil},
	}
	msToken := pairs["msToken"]
	if msToken == "" {
		msToken = pairs["ms_token"]
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, buildDoubaoCommerceURL(endpoint, msToken, fp), bytes.NewReader([]byte(requestBody)))
	if err != nil {
		return nil, err
	}
	ua := doubaoDefaultUserAgent
	referer := doubaoDefaultReferer
	secCHUA := doubaoDefaultSecCHUA
	if fp != nil {
		if strings.TrimSpace(fp.UserAgent) != "" {
			ua = fp.UserAgent
		}
		if strings.TrimSpace(fp.Referer) != "" {
			referer = fp.Referer
		}
		if strings.TrimSpace(fp.SecCHUA) != "" {
			secCHUA = fp.SecCHUA
		}
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", referer)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("sec-ch-ua", secCHUA)
	req.Header.Set("sec-ch-ua-mobile", "?0")
	req.Header.Set("sec-ch-ua-platform", `"Windows"`)
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "cors")
	req.Header.Set("sec-fetch-site", "same-origin")
	req.Header.Set("agw-js-conv", "str")
	req.Header.Set("x-flow-trace", newDoubaoFlowTrace())
	req.Header.Set("last-event-id", "undefined")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", cookieHeader)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("doubao quota request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, rateLimitProbeMaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read doubao quota response: %w", err)
	}
	if len(body) > rateLimitProbeMaxBodyBytes {
		return nil, errors.New("doubao quota response too large")
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("doubao quota session rejected: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("doubao quota http %d", resp.StatusCode)
	}
	return body, nil
}

type doubaoFlexNumber struct {
	Set   bool
	Value float64
}

func (n *doubaoFlexNumber) UnmarshalJSON(raw []byte) error {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return nil
		}
		s = strings.TrimSpace(str)
	}
	s = strings.TrimSuffix(s, "%")
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	cleaned := b.String()
	if cleaned == "" || cleaned == "-" || cleaned == "." {
		return nil
	}
	v, err := strconv.ParseFloat(cleaned, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	n.Set = true
	n.Value = v
	return nil
}

type doubaoFlexInt64 struct {
	Set   bool
	Value int64
}

func (n *doubaoFlexInt64) UnmarshalJSON(raw []byte) error {
	var f doubaoFlexNumber
	if err := f.UnmarshalJSON(raw); err != nil || !f.Set {
		return nil
	}
	n.Set = true
	n.Value = int64(f.Value)
	return nil
}

type doubaoRawWindowLimit struct {
	WindowType  doubaoFlexInt64  `json:"window_type"`
	UsedPercent doubaoFlexNumber `json:"used_percent"`
	StartTime   doubaoFlexInt64  `json:"start_time"`
	EndTime     doubaoFlexInt64  `json:"end_time"`
	TotalAmount doubaoFlexNumber `json:"total_amount"`
	UsedAmount  doubaoFlexNumber `json:"used_amount"`
}

type doubaoQuotaGroup struct {
	FeatureGroupName string                 `json:"feature_group_name"`
	WindowLimits     []doubaoRawWindowLimit `json:"window_limits"`
}

type doubaoQuotaSection struct {
	UsageExhausted    *bool              `json:"usage_exhausted"`
	WindowLimitGroups []doubaoQuotaGroup `json:"window_limit_groups"`
}

type doubaoQuotaData struct {
	WindowLimitSection           *doubaoQuotaSection `json:"window_limit_section"`
	EnterpriseWindowLimitSection *doubaoQuotaSection `json:"enterprise_window_limit_section"`
	IncentiveQuotaSection        *doubaoQuotaSection `json:"incentive_quota_section"`
	CurrentSubscription          *struct {
		Display *struct {
			ShortName   string `json:"short_name"`
			ProductName string `json:"product_name"`
		} `json:"display"`
	} `json:"current_subscription"`
	MemberInfo *struct {
		HasActiveSubscription *bool `json:"hasActiveSubscription"`
	} `json:"member_info"`
}

type doubaoQuotaEnvelope struct {
	Code    *int             `json:"code"`
	Msg     string           `json:"msg"`
	Message string           `json:"message"`
	Data    *doubaoQuotaData `json:"data"`
}

func doubaoSectionHasActiveGroups(section *doubaoQuotaSection) bool {
	if section == nil {
		return false
	}
	for _, g := range section.WindowLimitGroups {
		if len(g.WindowLimits) > 0 {
			return true
		}
	}
	return false
}

// evaluateDoubaoQuotaExhausted mirrors the reference rule: an exhausted bonus
// grant must not mark the whole account exhausted while the main window still
// has headroom. Only active sections participate.
func evaluateDoubaoQuotaExhausted(data *doubaoQuotaData) bool {
	if data == nil {
		return false
	}
	var activeFlags []bool
	if data.WindowLimitSection != nil && data.WindowLimitSection.UsageExhausted != nil {
		activeFlags = append(activeFlags, *data.WindowLimitSection.UsageExhausted)
	}
	if data.EnterpriseWindowLimitSection != nil && data.EnterpriseWindowLimitSection.UsageExhausted != nil && doubaoSectionHasActiveGroups(data.EnterpriseWindowLimitSection) {
		activeFlags = append(activeFlags, *data.EnterpriseWindowLimitSection.UsageExhausted)
	}
	if data.IncentiveQuotaSection != nil && data.IncentiveQuotaSection.UsageExhausted != nil && doubaoSectionHasActiveGroups(data.IncentiveQuotaSection) {
		activeFlags = append(activeFlags, *data.IncentiveQuotaSection.UsageExhausted)
	}
	if len(activeFlags) == 0 {
		for _, section := range []*doubaoQuotaSection{data.WindowLimitSection, data.EnterpriseWindowLimitSection, data.IncentiveQuotaSection} {
			if section != nil && section.UsageExhausted != nil {
				activeFlags = append(activeFlags, *section.UsageExhausted)
			}
		}
	}
	if len(activeFlags) == 0 {
		return false
	}
	for _, exhausted := range activeFlags {
		if !exhausted {
			return false
		}
	}
	return true
}

func doubaoWindowMeta(windowType int) (kind, label string) {
	switch windowType {
	case 4:
		// Current main allowance since the 2026-11 repricing: package credits.
		return RateLimitWindowOther, "套餐积分"
	case 3:
		// Promotional grant points. They update with account activity instead of
		// resetting on a schedule.
		return RateLimitWindowOther, "活动赠送积分"
	case 1:
		// Legacy 5-hour window (kept for accounts/rollbacks still returning it).
		return RateLimitWindowSession, "5 小时积分"
	case 2:
		// Legacy weekly window.
		return RateLimitWindowWeekly, "周积分"
	default:
		return "", ""
	}
}

func doubaoTimestamp(v doubaoFlexInt64) (time.Time, bool) {
	if !v.Set || v.Value <= 0 {
		return time.Time{}, false
	}
	// Live payloads use epoch milliseconds; accept seconds defensively.
	if v.Value > 1e11 {
		return time.UnixMilli(v.Value).UTC(), true
	}
	return time.Unix(v.Value, 0).UTC(), true
}

func formatDoubaoAmount(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return ""
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var out string
	if math.Abs(v-math.Round(v)) < 1e-6 {
		digits := strconv.FormatInt(int64(math.Round(v)), 10)
		for i, r := range digits {
			if i > 0 && (len(digits)-i)%3 == 0 {
				out += ","
			}
			out += string(r)
		}
	} else {
		out = strconv.FormatFloat(v, 'f', 2, 64)
		out = strings.TrimRight(strings.TrimRight(out, "0"), ".")
	}
	if neg {
		return "-" + out
	}
	return out
}

func doubaoWindowDetail(raw doubaoRawWindowLimit, usedPct float64) string {
	total, hasTotal := raw.TotalAmount.Value, raw.TotalAmount.Set
	used, hasUsed := raw.UsedAmount.Value, raw.UsedAmount.Set
	if !hasUsed && hasTotal && total > 0 {
		used, hasUsed = total*usedPct/100, true
	}
	switch {
	case hasUsed && hasTotal:
		remaining := total - used
		if remaining < 0 {
			remaining = 0
		}
		return "剩余 " + formatDoubaoAmount(remaining) + " / " + formatDoubaoAmount(total)
	case hasTotal:
		return "共 " + formatDoubaoAmount(total)
	default:
		return ""
	}
}

func decodeDoubaoQuotaPayload(body []byte, observedAt time.Time) (*RateLimitSnapshot, error) {
	var env doubaoQuotaEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode doubao quota response: %w", err)
	}
	if env.Code != nil && *env.Code != 0 {
		msg := strings.TrimSpace(env.Msg)
		if msg == "" {
			msg = strings.TrimSpace(env.Message)
		}
		if msg != "" {
			return nil, fmt.Errorf("doubao quota error %d: %s", *env.Code, msg)
		}
		return nil, fmt.Errorf("doubao quota error %d", *env.Code)
	}
	if env.Data == nil {
		return nil, errors.New("doubao quota response missing data")
	}
	data := env.Data

	var windows []RateLimitWindow
	addSection := func(section *doubaoQuotaSection) {
		if section == nil {
			return
		}
		for _, group := range section.WindowLimitGroups {
			for _, raw := range group.WindowLimits {
				if !raw.WindowType.Set {
					continue
				}
				windowType := int(raw.WindowType.Value)
				kind, label := doubaoWindowMeta(windowType)
				if kind == "" {
					continue
				}
				usedPct := 0.0
				if raw.UsedPercent.Set {
					usedPct = raw.UsedPercent.Value
				} else if raw.UsedAmount.Set && raw.TotalAmount.Set && raw.TotalAmount.Value > 0 {
					usedPct = raw.UsedAmount.Value / raw.TotalAmount.Value * 100
				}
				used := clampPercent(usedPct)
				if used == nil {
					used = new(float64)
				}
				window := RateLimitWindow{
					Kind:        kind,
					Label:       label,
					UsedPercent: used,
					Detail:      doubaoWindowDetail(raw, *used),
				}
				// Doubao points do not reset on a schedule; they only update when
				// usage or grants change. Leave resets_at / window_minutes empty so
				// the UI never shows a reset countdown for them.
				status := RateLimitStatusAllowed
				if *used >= 100 {
					status = RateLimitStatusRejected
				} else if *used >= 70 {
					status = RateLimitStatusWarning
				}
				window.Status = status
				windows = append(windows, window)
			}
		}
	}
	addSection(data.WindowLimitSection)
	addSection(data.IncentiveQuotaSection)
	if len(windows) == 0 {
		return nil, nil
	}
	sortRateLimitWindows(windows)

	plan := ""
	if data.CurrentSubscription != nil && data.CurrentSubscription.Display != nil {
		plan = strings.TrimSpace(data.CurrentSubscription.Display.ShortName)
		if plan == "" {
			plan = strings.TrimSpace(data.CurrentSubscription.Display.ProductName)
		}
	}
	overall := RateLimitStatusAllowed
	if evaluateDoubaoQuotaExhausted(data) {
		overall = RateLimitStatusRejected
	} else {
		for _, w := range windows {
			if w.Status == RateLimitStatusWarning {
				overall = RateLimitStatusWarning
				break
			}
		}
	}
	return &RateLimitSnapshot{
		PlanType:   plan,
		Status:     overall,
		Windows:    windows,
		ObservedAt: observedAt.UTC(),
	}, nil
}

// probeDoubaoRateLimits reads the sealed browser session and queries the same
// read-only subscription summary endpoint the official page uses. Missing login
// returns (nil, nil) so an unconfigured runtime simply shows no quota, just
// like DSH without credentials.
func probeDoubaoRateLimits(ctx context.Context, _ Command) (*RateLimitSnapshot, error) {
	if runtime.GOOS != "windows" {
		return nil, nil
	}
	cookieHeader, pairs, err := loadDoubaoQuotaCredentials()
	if err != nil {
		if errors.Is(err, errDoubaoQuotaNotLoggedIn) {
			return nil, nil
		}
		return nil, err
	}
	fp := loadDoubaoQuotaFingerprint()
	body, err := fetchDoubaoQuota(ctx, cookieHeader, pairs, fp)
	if err != nil {
		return nil, err
	}
	snapshot, err := decodeDoubaoQuotaPayload(body, time.Now())
	if err != nil || snapshot == nil {
		return snapshot, err
	}
	// Usage statistics are additive: a failure here must never blank the
	// live points balance that the primary quota request already returned.
	// Keep the last good summary so one transient failure does not make the
	// usage panel vanish until the next 10-minute probe.
	if usageBody, usageErr := fetchDoubaoUsageStatistics(ctx, cookieHeader, pairs, fp); usageErr == nil {
		if usage, decodeErr := decodeDoubaoUsageStatisticsPayload(usageBody); decodeErr == nil && usage != nil {
			setCachedDoubaoUsage(usage)
			snapshot.Usage = usage
		}
	}
	if snapshot.Usage == nil {
		snapshot.Usage = getCachedDoubaoUsage()
	}
	return snapshot, nil
}

var doubaoUsageCache struct {
	sync.Mutex
	usage *RateLimitUsage
}

func getCachedDoubaoUsage() *RateLimitUsage {
	doubaoUsageCache.Lock()
	defer doubaoUsageCache.Unlock()
	return doubaoUsageCache.usage
}

func setCachedDoubaoUsage(usage *RateLimitUsage) {
	doubaoUsageCache.Lock()
	doubaoUsageCache.usage = usage
	doubaoUsageCache.Unlock()
}

type doubaoUsageStatisticsPayload struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Summary struct {
			DeductedPoints doubaoFlexNumber `json:"deducted_points"`
			ExemptedPoints doubaoFlexNumber `json:"exempted_points"`
			TotalPoints    doubaoFlexNumber `json:"total_points"`
		} `json:"summary"`
		DailyTrends []struct {
			Date           string           `json:"date"`
			DeductedPoints doubaoFlexNumber `json:"deducted_points"`
			ExemptedPoints doubaoFlexNumber `json:"exempted_points"`
			TotalPoints    doubaoFlexNumber `json:"total_points"`
		} `json:"daily_trends"`
	} `json:"data"`
}

// decodeDoubaoUsageStatisticsPayload maps Doubao's official trailing-30-day
// points statistics into the snapshot's optional Usage block.
func decodeDoubaoUsageStatisticsPayload(body []byte) (*RateLimitUsage, error) {
	var payload doubaoUsageStatisticsPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode doubao usage statistics: %w", err)
	}
	if payload.Code != 0 {
		return nil, fmt.Errorf("doubao usage statistics error: code=%d msg=%s", payload.Code, payload.Msg)
	}
	days := make([]RateLimitUsageDay, 0, len(payload.Data.DailyTrends))
	for _, row := range payload.Data.DailyTrends {
		date := strings.TrimSpace(row.Date)
		if _, err := time.Parse("2006-01-02", date); err != nil {
			continue
		}
		days = append(days, RateLimitUsageDay{
			Date:     date,
			Total:    row.TotalPoints.Value,
			Deducted: row.DeductedPoints.Value,
			Exempted: row.ExemptedPoints.Value,
		})
	}
	if len(days) == 0 {
		return nil, errors.New("doubao usage statistics returned no daily entries")
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	summary := payload.Data.Summary
	if !summary.TotalPoints.Set {
		summary.TotalPoints.Value = summary.DeductedPoints.Value + summary.ExemptedPoints.Value
	}
	return &RateLimitUsage{
		Unit:     "points",
		Days:     len(days),
		Total:    summary.TotalPoints.Value,
		Deducted: summary.DeductedPoints.Value,
		Exempted: summary.ExemptedPoints.Value,
		Daily:    days,
	}, nil
}
