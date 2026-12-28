package agent

import (
	"testing"
	"time"
)

func TestParseWorkBuddyCreditsStableTotalAfterConsumption(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.Local)

	activeGift := map[string]any{
		"PackageName":           "Buddy AI个人国内运营裂变包",
		"CapacityType":          float64(1),
		"CapacityUnit":          "credits",
		"SubProductCode":        "sp_tcaca_codebuddyide_bonus_pack",
		"CapacitySizePrecise":   "100",
		"CapacityRemainPrecise": "40",
		"CapacityUsedPrecise":   "60",
		"CycleCapacityRemain":   float64(40),
		"ExpiredTime":           "2027-01-28 00:10:00",
		"CycleEndTime":          "2027-01-28 00:10:00",
		"Status":                float64(0),
	}
	exhaustedGift := map[string]any{
		"PackageName":           "Buddy AI个人国内运营裂变包",
		"CapacityType":          float64(1),
		"CapacityUnit":          "credits",
		"SubProductCode":        "sp_tcaca_codebuddyide_bonus_pack",
		"CapacitySizePrecise":   "100",
		"CapacityRemainPrecise": "0",
		"CapacityUsedPrecise":   "100",
		"CycleCapacityRemain":   float64(0),
		// ExpiredTime is rewritten to the exhaustion time, while CycleEndTime
		// keeps the package's natural monthly validity.
		"ExpiredTime":  "2026-12-29 09:30:00",
		"CycleEndTime": "2027-01-12 00:10:00",
		"Status":       float64(3),
	}
	monthly := map[string]any{
		"PackageName":                "Buddy AI个人体验版",
		"CapacityType":               float64(4),
		"CapacityUnit":               "credits",
		"SubProductCode":             "sp_tcaca_codebuddy_ide",
		"CapacitySizePrecise":        "500",
		"CapacityRemainPrecise":      "500",
		"CapacityUsedPrecise":        "0",
		"CycleCapacitySizePrecise":   "500",
		"CycleCapacityRemainPrecise": "0",
		"CycleCapacityUsedPrecise":   "500",
		"CycleEndTime":               "2026-12-31 23:59:59",
		"Status":                     float64(0),
	}
	expiredGift := map[string]any{
		"PackageName":           "Buddy AI个人国内运营裂变包",
		"CapacityType":          float64(1),
		"CapacityUnit":          "credits",
		"SubProductCode":        "sp_tcaca_codebuddyide_bonus_pack",
		"CapacitySizePrecise":   "100",
		"CapacityRemainPrecise": "100",
		"CycleEndTime":          "2026-12-28 23:59:59",
		"Status":                float64(3),
	}

	got := parseWorkBuddyCredits([]any{activeGift, exhaustedGift, monthly, expiredGift}, now)
	if got.Total != 540 {
		t.Fatalf("remaining = %v, want 540 (40 active gift + 500 monthly CapacityRemain)", got.Total)
	}
	if got.TotalSize != 700 {
		t.Fatalf("total_size = %v, want 700 (both gift cycles + monthly, excluding naturally expired)", got.TotalSize)
	}
	if len(got.Packages) != 3 {
		t.Fatalf("packages = %d, want 3 active natural cycles", len(got.Packages))
	}

	// Fully consume the active gift today. Remaining drops by 40, but the
	// day's total capacity must stay fixed.
	activeGift["CapacityRemainPrecise"] = "0"
	activeGift["CapacityUsedPrecise"] = "100"
	activeGift["ExpiredTime"] = "2026-12-29 09:55:00"
	activeGift["CycleCapacityRemain"] = float64(0)
	activeGift["Status"] = float64(3)

	after := parseWorkBuddyCredits([]any{activeGift, exhaustedGift, monthly, expiredGift}, now)
	if after.Total != 500 {
		t.Fatalf("remaining after consumption = %v, want 500", after.Total)
	}
	if after.TotalSize != got.TotalSize {
		t.Fatalf("total_size changed after consumption: got %v, want %v", after.TotalSize, got.TotalSize)
	}
}
