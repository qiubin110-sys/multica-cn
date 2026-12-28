package agent

import (
	"math"
	"runtime"
	"testing"
	"time"
)

func TestDecodeDoubaoQuotaPayload_MapsWindows(t *testing.T) {
	body := []byte(`{
		"code": 0,
		"msg": "",
		"data": {
			"current_subscription": {"display": {"short_name": "标准套餐", "product_name": "豆包标准套餐"}},
			"member_info": {"hasActiveSubscription": true},
			"window_limit_section": {
				"usage_exhausted": false,
				"window_limit_groups": [{
					"feature_group_name": "套餐积分",
					"window_limits": [{
						"window_type": 4,
						"start_time": 1767225600000,
						"end_time": 1769817600000,
						"total_amount": "9,000",
						"used_amount": "449"
					}]
				}]
			},
			"incentive_quota_section": {
				"usage_exhausted": false,
				"window_limit_groups": [{
					"feature_group_name": "活动赠送额度",
					"window_limits": [{
						"window_type": 3,
						"used_percent": 30,
						"start_time": 0,
						"end_time": 1769904000000,
						"total_amount": 1000,
						"used_amount": 300
					}]
				}]
			}
		}
	}`)
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	snap, err := decodeDoubaoQuotaPayload(body, now)
	if err != nil {
		t.Fatalf("decodeDoubaoQuotaPayload() error = %v", err)
	}
	if snap == nil {
		t.Fatal("decodeDoubaoQuotaPayload() = nil, want snapshot")
	}
	if snap.PlanType != "标准套餐" {
		t.Fatalf("PlanType = %q, want 标准套餐", snap.PlanType)
	}
	if snap.Status != RateLimitStatusAllowed {
		t.Fatalf("Status = %q, want allowed", snap.Status)
	}
	if !snap.ObservedAt.Equal(now) {
		t.Fatalf("ObservedAt = %v, want %v", snap.ObservedAt, now)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("len(Windows) = %d, want 2: %+v", len(snap.Windows), snap.Windows)
	}

	var packageWindow, incentiveWindow *RateLimitWindow
	for i := range snap.Windows {
		switch snap.Windows[i].Label {
		case "套餐积分":
			packageWindow = &snap.Windows[i]
		case "活动赠送积分":
			incentiveWindow = &snap.Windows[i]
		}
	}
	if packageWindow == nil || incentiveWindow == nil {
		t.Fatalf("missing expected windows: %+v", snap.Windows)
	}
	if packageWindow.Kind != RateLimitWindowOther {
		t.Fatalf("package kind = %q, want other", packageWindow.Kind)
	}
	if packageWindow.UsedPercent == nil || math.Abs(*packageWindow.UsedPercent-449.0/9000.0*100) > 1e-6 {
		t.Fatalf("package UsedPercent = %v, want ~4.9889", packageWindow.UsedPercent)
	}
	if packageWindow.Detail != "剩余 8,551 / 9,000" {
		t.Fatalf("package Detail = %q, want 剩余 8,551 / 9,000", packageWindow.Detail)
	}
	if packageWindow.ResetsAt != nil || packageWindow.WindowMinutes != 0 {
		t.Fatalf("package reset fields = (%v, %d), want nil/0: points do not reset", packageWindow.ResetsAt, packageWindow.WindowMinutes)
	}
	if packageWindow.Status != RateLimitStatusAllowed {
		t.Fatalf("package Status = %q, want allowed", packageWindow.Status)
	}

	if incentiveWindow.Kind != RateLimitWindowOther {
		t.Fatalf("incentive kind = %q, want other", incentiveWindow.Kind)
	}
	if incentiveWindow.UsedPercent == nil || *incentiveWindow.UsedPercent != 30 {
		t.Fatalf("incentive UsedPercent = %v, want 30", incentiveWindow.UsedPercent)
	}
	if incentiveWindow.WindowMinutes != 0 || incentiveWindow.ResetsAt != nil {
		t.Fatalf("incentive reset fields = (%v, %d), want nil/0", incentiveWindow.ResetsAt, incentiveWindow.WindowMinutes)
	}
	if incentiveWindow.Detail != "剩余 700 / 1,000" {
		t.Fatalf("incentive Detail = %q, want 剩余 700 / 1,000", incentiveWindow.Detail)
	}
}

func TestDecodeDoubaoQuotaPayload_LegacyAndUnknownWindows(t *testing.T) {
	body := []byte(`{
		"code": 0,
		"data": {
			"window_limit_section": {
				"usage_exhausted": true,
				"window_limit_groups": [{
					"window_limits": [
						{"window_type": 1, "used_percent": 50, "start_time": 1767225600000, "end_time": 1767243600000},
						{"window_type": 2, "used_percent": 96, "start_time": 1767225600000, "end_time": 1767830400000},
						{"window_type": 99, "used_percent": 10}
					]
				}]
			}
		}
	}`)
	snap, err := decodeDoubaoQuotaPayload(body, time.Now())
	if err != nil {
		t.Fatalf("decodeDoubaoQuotaPayload() error = %v", err)
	}
	if snap == nil {
		t.Fatal("snapshot = nil, want legacy windows")
	}
	if snap.Status != RateLimitStatusRejected {
		t.Fatalf("Status = %q, want rejected when the only active section is exhausted", snap.Status)
	}
	if len(snap.Windows) != 2 {
		t.Fatalf("len(Windows) = %d, want 2 (unknown type ignored): %+v", len(snap.Windows), snap.Windows)
	}
	// sortRateLimitWindows orders session before weekly.
	if snap.Windows[0].Label != "5 小时积分" || snap.Windows[0].WindowMinutes != 0 || snap.Windows[0].ResetsAt != nil {
		t.Fatalf("session window = %+v, want 5 小时积分 with no reset countdown", snap.Windows[0])
	}
	if snap.Windows[1].Label != "周积分" || snap.Windows[1].Status != RateLimitStatusWarning || snap.Windows[1].ResetsAt != nil {
		t.Fatalf("weekly window = %+v, want 周积分 / warning / no reset", snap.Windows[1])
	}
}

func TestDecodeDoubaoQuotaPayload_ZeroExpiredWindowDoesNotInventReset(t *testing.T) {
	body := []byte(`{
		"code": 0,
		"data": {
			"window_limit_section": {
				"usage_exhausted": false,
				"window_limit_groups": [{
					"window_limits": [{"window_type": 4, "total_amount": "2,100", "used_amount": 0}]
				}]
			}
		}
	}`)
	snap, err := decodeDoubaoQuotaPayload(body, time.Now())
	if err != nil || snap == nil || len(snap.Windows) != 1 {
		t.Fatalf("decode = (%+v, %v), want one window", snap, err)
	}
	win := snap.Windows[0]
	if win.ResetsAt != nil {
		t.Fatalf("ResetsAt = %v, want nil when both timestamps are zero", win.ResetsAt)
	}
	if win.Detail != "剩余 2,100 / 2,100" {
		t.Fatalf("Detail = %q", win.Detail)
	}
}

func TestDecodeDoubaoQuotaPayload_Errors(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "business error", body: `{"code":710022004,"msg":"risk challenge","data":null}`},
		{name: "missing data", body: `{"code":0,"data":null}`},
		{name: "invalid json", body: `not-json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeDoubaoQuotaPayload([]byte(tc.body), time.Now()); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestDecodeDoubaoUsageStatisticsPayload_SortsAndParsesNumbers(t *testing.T) {
	body := []byte(`{
		"code": 0,
		"msg": "",
		"data": {
			"summary": {"deducted_points": "6,603.35", "exempted_points": 421.45, "total_points": "7,024.8"},
			"daily_trends": [
				{"date": "2026-12-27", "deducted_points": "12.5", "exempted_points": 2.5, "total_points": "15"},
				{"date": "not-a-date", "total_points": 999},
				{"date": "2026-12-26", "deducted_points": 0, "exempted_points": 0, "total_points": 0}
			]
		}
	}`)
	usage, err := decodeDoubaoUsageStatisticsPayload(body)
	if err != nil {
		t.Fatalf("decodeDoubaoUsageStatisticsPayload() error = %v", err)
	}
	if usage == nil {
		t.Fatal("usage = nil, want summary")
	}
	if usage.Unit != "points" || usage.Days != 2 {
		t.Fatalf("unit/days = %q/%d, want points/2", usage.Unit, usage.Days)
	}
	if math.Abs(usage.Total-7024.8) > 1e-6 || math.Abs(usage.Deducted-6603.35) > 1e-6 || math.Abs(usage.Exempted-421.45) > 1e-6 {
		t.Fatalf("summary = %+v, want 7024.8/6603.35/421.45", usage)
	}
	if len(usage.Daily) != 2 || usage.Daily[0].Date != "2026-12-26" || usage.Daily[1].Date != "2026-12-27" {
		t.Fatalf("daily order = %+v, want 12-26 then 12-27", usage.Daily)
	}
	if usage.Daily[1].Total != 15 || usage.Daily[1].Deducted != 12.5 || usage.Daily[1].Exempted != 2.5 {
		t.Fatalf("12-27 row = %+v, want 15/12.5/2.5", usage.Daily[1])
	}
}

func TestDecodeDoubaoUsageStatisticsPayload_ErrorsAndFallbackTotal(t *testing.T) {
	if _, err := decodeDoubaoUsageStatisticsPayload([]byte(`{"code":710022004,"msg":"risk challenge"}`)); err == nil {
		t.Fatal("business error: want error, got nil")
	}
	if _, err := decodeDoubaoUsageStatisticsPayload([]byte(`{"code":0,"data":{"daily_trends":[]}}`)); err == nil {
		t.Fatal("empty daily_trends: want error, got nil")
	}
	usage, err := decodeDoubaoUsageStatisticsPayload([]byte(`{"code":0,"data":{"summary":{"deducted_points":3,"exempted_points":4},"daily_trends":[{"date":"2026-12-27","total_points":7}]}}`))
	if err != nil {
		t.Fatalf("fallback total: %v", err)
	}
	if usage.Total != 7 {
		t.Fatalf("fallback total = %v, want 7", usage.Total)
	}
}

func TestFormatDoubaoAmount(t *testing.T) {
	for _, tc := range []struct {
		in   float64
		want string
	}{
		{0, "0"},
		{449, "449"},
		{9000, "9,000"},
		{1234567, "1,234,567"},
		{12.345, "12.35"},
		{10.0, "10"},
	} {
		if got := formatDoubaoAmount(tc.in); got != tc.want {
			t.Errorf("formatDoubaoAmount(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDoubaoDPAPIRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows DPAPI only")
	}
	plain := []byte(`{"header":"sessionid=abc","pairs":[["sessionid","abc"]]}`)
	sealed, err := doubaoDPAPIProtect(plain)
	if err != nil {
		t.Fatalf("doubaoDPAPIProtect() error = %v", err)
	}
	if string(sealed) == string(plain) {
		t.Fatal("DPAPI output is still plaintext")
	}
	got, err := doubaoDPAPIUnprotect(sealed)
	if err != nil {
		t.Fatalf("doubaoDPAPIUnprotect() error = %v", err)
	}
	if string(got) != string(plain) {
		t.Fatalf("round trip = %q, want %q", got, plain)
	}
	if _, err := doubaoDPAPIUnprotect([]byte("not-a-valid-dpapi-blob")); err == nil {
		t.Fatal("unprotect of invalid blob returned nil error")
	}
}
