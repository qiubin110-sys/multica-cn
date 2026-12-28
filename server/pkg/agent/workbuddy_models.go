package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var workbuddySupportedModelsRE = regexp.MustCompile(`(?s)Currently supported:\s*\(([^)]+)\)`)

type workbuddyAccountModel struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Credits string `json:"credits"`
}

// discoverWorkbuddyModels enumerates the WorkBuddy bundled CLI's supported
// model IDs from `--help`, then joins them with the signed-in account product
// config cache for labels and per-model credits multipliers. The lite bundle
// cannot complete the CodeBuddy ACP discovery handshake, so ACP-only discovery
// left the picker on a stale five-model fallback.
func discoverWorkbuddyModels(ctx context.Context, runtimeCmd Command) (Catalog, error) {
	if runtimeCmd.Path == "" {
		runtimeCmd.Path = "workbuddy"
	}
	if _, err := exec.LookPath(runtimeCmd.Path); err != nil {
		return Catalog{Fallback: true}, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := runtimeCmd.exec(runCtx, "--help")
	hideAgentWindow(cmd)
	out, _ := outputOwned(cmd, runtimeCmd.logger)
	ids := parseWorkbuddySupportedModelIDs(string(out))
	if len(ids) == 0 {
		return Catalog{Fallback: true}, nil
	}
	meta := loadWorkBuddyAccountModels()
	models := make([]Model, 0, len(ids))
	for _, id := range ids {
		m := Model{ID: id, Label: id, Provider: "workbuddy"}
		if info, ok := meta[id]; ok {
			if name := strings.TrimSpace(info.Name); name != "" {
				m.Label = name
			}
			m.Multiplier = normalizeWorkBuddyCredits(info.Credits)
		}
		models = append(models, m)
	}
	return Catalog{Models: models}, nil
}

func parseWorkbuddySupportedModelIDs(help string) []string {
	m := workbuddySupportedModelsRE.FindStringSubmatch(help)
	if len(m) != 2 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(m[1], ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func normalizeWorkBuddyCredits(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "x") || strings.HasPrefix(s, "X") {
		return "x" + s[1:]
	}
	return "x" + s
}

func loadWorkBuddyAccountModels() map[string]workbuddyAccountModel {
	dir := workBuddyConfigDir()
	if dir == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, "cache", "acc-product-config-v3-*.json"))
	if len(files) == 0 {
		return nil
	}
	type cachedFile struct {
		path    string
		modTime time.Time
	}
	candidates := make([]cachedFile, 0, len(files))
	for _, p := range files {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			candidates = append(candidates, cachedFile{path: p, modTime: info.ModTime()})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].modTime.After(candidates[j].modTime) })
	for _, candidate := range candidates {
		raw, err := os.ReadFile(candidate.path)
		if err != nil {
			continue
		}
		var cfg struct {
			Models []workbuddyAccountModel `json:"models"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg.Models) == 0 {
			continue
		}
		out := make(map[string]workbuddyAccountModel, len(cfg.Models))
		for _, m := range cfg.Models {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			m.ID = id
			out[id] = m
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}
