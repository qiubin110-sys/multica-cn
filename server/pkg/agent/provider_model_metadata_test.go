package agent

import (
	"reflect"
	"testing"
)

func TestParseWorkbuddySupportedModelIDs(t *testing.T) {
	help := "  --model <model>  Model for the current session. Currently supported: (fast-model, balanced-model, glm-5.4, glm-5.4)"
	got := parseWorkbuddySupportedModelIDs(help)
	want := []string{"fast-model", "balanced-model", "glm-5.4"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := parseWorkbuddySupportedModelIDs("no model list"); len(got) != 0 {
		t.Fatalf("expected nil, got %v", got)
	}
}

func TestNormalizeWorkBuddyCredits(t *testing.T) {
	cases := map[string]string{
		"x0.51": "x0.51",
		"X0.69": "x0.69",
		"0.11":  "x0.11",
		"":      "",
	}
	for in, want := range cases {
		if got := normalizeWorkBuddyCredits(in); got != want {
			t.Errorf("normalizeWorkBuddyCredits(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseDoubaoBriefListMultipliers(t *testing.T) {
	body := []byte(`{
		"data": {"entry_list": [
			{"action_type": 7, "active_switch_conf": {"menu_conf": {"item_list": []}}},
			{"action_type": 11, "active_switch_conf": {"menu_conf": {"item_list": [
				{"model_item_key": "seed-2-2-preview", "tag_list": [{"text": "限时优惠 0.05x"}]},
				{"model_item_key": "person-kimi-k3-1-pro-261111", "tag_list": [{"text": "0.95x"}]},
				{"model_item_key": "person-minimax-m4-highspeed", "tag_list": [{"text": "0.76X"}]},
				{"model_item_key": "9", "tag_list": [{"text": "小额免费"}]},
				{"model_item_key": "person-glm-5-4", "tag_list": [{"text": "新上线"}]}
			]}}}
		]}
	}`)
	got := parseDoubaoBriefListMultipliers(body)
	want := map[string]string{
		"seed-2-2-preview":            "0.05x",
		"person-kimi-k3-1-pro-261111": "0.95x",
		"person-minimax-m4-highspeed": "0.76x",
		"9":                           "小额免费",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
