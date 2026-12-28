package agent

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const (
	doubaoBriefListEndpoint = "https://www.doubao.com/alice/slot/action_bar_v3/brief_list"
	doubaoBriefListBotID    = "7338286299411103781"
)

var doubaoMultiplierPattern = regexp.MustCompile(`(?i)^(\d+(?:\.\d+)?)\s*x$`)

// fetchDoubaoModelMultipliers reads the account's official model menu from the
// same brief_list endpoint the Doubao client/CLI uses. The CLI's model list
// output omits pricing tags, while the raw menu carries the credits multiplier
// as a tag (for example "0.95x", "限时优惠 0.05x", or "小额免费").
func fetchDoubaoModelMultipliers(ctx context.Context) map[string]string {
	cookieHeader, pairs, err := loadDoubaoQuotaCredentials()
	if err != nil {
		return nil
	}
	fp := loadDoubaoQuotaFingerprint()
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, err := fetchDoubaoCommerce(probeCtx, doubaoBriefListEndpoint,
		`{"bot_id":"`+doubaoBriefListBotID+`","language_code":"zh-CN"}`,
		cookieHeader, pairs, fp)
	if err != nil {
		return nil
	}
	return parseDoubaoBriefListMultipliers(body)
}

func parseDoubaoBriefListMultipliers(body []byte) map[string]string {
	var payload struct {
		Data struct {
			EntryList []struct {
				ActionType       int `json:"action_type"`
				ActiveSwitchConf struct {
					MenuConf struct {
						ItemList []struct {
							ModelItemKey string `json:"model_item_key"`
							TagList      []struct {
								Text string `json:"text"`
							} `json:"tag_list"`
						} `json:"item_list"`
					} `json:"menu_conf"`
				} `json:"active_switch_conf"`
			} `json:"entry_list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	out := map[string]string{}
	for _, entry := range payload.Data.EntryList {
		if entry.ActionType != 11 {
			continue
		}
		for _, item := range entry.ActiveSwitchConf.MenuConf.ItemList {
			id := strings.TrimSpace(item.ModelItemKey)
			if id == "" {
				continue
			}
			for _, tag := range item.TagList {
				if v := doubaoMultiplierFromTag(tag.Text); v != "" {
					out[id] = v
					break
				}
			}
		}
	}
	return out
}

func doubaoMultiplierFromTag(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.Contains(s, "免费") || strings.Contains(lower, "free") {
		return s
	}
	// Tags often prepend a promo/status label: "限时优惠 0.05x" /
	// "1214 更新 0.01x". Extract the multiplier token itself.
	fields := strings.Fields(s)
	for i := len(fields) - 1; i >= 0; i-- {
		f := strings.TrimSpace(fields[i])
		if m := doubaoMultiplierPattern.FindStringSubmatch(f); len(m) == 2 {
			return m[1] + "x"
		}
	}
	return ""
}
