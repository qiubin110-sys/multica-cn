package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// `multica runtime profile ...` — custom runtime profiles (MUL-3284)
//
// A runtime profile lets a workspace declare a custom agent runtime built on
// top of a supported protocol family (the routing backend) but launched via a
// site-specific command_name (e.g. a wrapper that injects credentials). The
// profile lives server-side and is bound to one machine in the workspace;
// only that machine's daemon resolves command_name at registration time.
//
// `set-path` / `unset-path` are the per-machine escape hatch: they record a
// profile_id -> absolute executable path mapping in this machine's local CLI
// config so the daemon can launch a profile whose command isn't on PATH (or
// pick a specific install among several). That mapping never leaves the
// machine — it is not sent to the server.

var runtimeProfileCmd = &cobra.Command{
	Use:   "profile",
	Short: "Manage custom runtime profiles",
}

var runtimeProfileListCmd = &cobra.Command{
	Use:   "list",
	Short: "List custom runtime profiles in the workspace",
	RunE:  runRuntimeProfileList,
}

var runtimeProfileCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a custom runtime profile",
	RunE:  runRuntimeProfileCreate,
}

var runtimeProfileUpdateCmd = &cobra.Command{
	Use:   "update <profile-id>",
	Short: "Update a custom runtime profile (protocol family is immutable)",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileUpdate,
}

var runtimeProfileDeleteCmd = &cobra.Command{
	Use:   "delete <profile-id>",
	Short: "Delete a custom runtime profile",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileDelete,
}

var runtimeProfileSetPathCmd = &cobra.Command{
	Use:   "set-path <profile-id>",
	Short: "Pin a per-machine executable path for a runtime profile (local only)",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileSetPath,
}

var runtimeProfileUnsetPathCmd = &cobra.Command{
	Use:   "unset-path <profile-id>",
	Short: "Remove a per-machine executable path override for a runtime profile",
	Args:  exactArgs(1),
	RunE:  runRuntimeProfileUnsetPath,
}

func init() {
	runtimeCmd.AddCommand(runtimeProfileCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileListCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileCreateCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileUpdateCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileDeleteCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileSetPathCmd)
	runtimeProfileCmd.AddCommand(runtimeProfileUnsetPathCmd)

	// list
	runtimeProfileListCmd.Flags().String("output", "table", "Output format: table or json")

	// create
	runtimeProfileCreateCmd.Flags().String("daemon-id", "", "Machine for this profile (defaults to this machine)")
	runtimeProfileCreateCmd.Flags().String("runtime-type", "", "Base runtime compatibility target (e.g. pi, omp, or openai_compatible)")
	runtimeProfileCreateCmd.Flags().String("protocol-family", "", "Legacy base protocol family (use --runtime-type for Oh-My-Pi)")
	runtimeProfileCreateCmd.Flags().String("command-name", "", "Executable the daemon resolves on PATH (required unless runtime is openai_compatible)")
	runtimeProfileCreateCmd.Flags().String("fixed-args", "", `Fixed launch arguments as a JSON array of strings, e.g. '["start","q36"]'`)
	runtimeProfileCreateCmd.Flags().String("display-name", "", "Human-readable profile name (required)")
	runtimeProfileCreateCmd.Flags().String("description", "", "Optional description")
	runtimeProfileCreateCmd.Flags().String("output", "json", "Output format: table or json")
	// BYOK (openai_compatible) flags. The API key is never accepted as argv:
	// use MULTICA_BYOK_API_KEY or pipe it via --api-key-stdin.
	runtimeProfileCreateCmd.Flags().String("base-url", "", "BYOK: OpenAI-compatible API prefix, e.g. https://host/api/v1 (HTTPS required)")
	runtimeProfileCreateCmd.Flags().String("default-model", "", "BYOK: default model id")
	runtimeProfileCreateCmd.Flags().String("model-allowlist", "", "BYOK: optional comma-separated model allowlist")
	runtimeProfileCreateCmd.Flags().Int("max-output-tokens", 4096, "BYOK: max output tokens per response")
	runtimeProfileCreateCmd.Flags().Int("timeout-sec", 600, "BYOK: task timeout in seconds")
	runtimeProfileCreateCmd.Flags().String("capability-level", "L1", "BYOK capability level: L0 (chat only) or L1 (local tools)")
	runtimeProfileCreateCmd.Flags().Bool("allow-private", false, "BYOK: allow private/loopback base_url hosts (metadata stays blocked)")
	runtimeProfileCreateCmd.Flags().Bool("api-key-stdin", false, "BYOK: read API key from stdin (or set MULTICA_BYOK_API_KEY)")

	// update
	runtimeProfileUpdateCmd.Flags().String("daemon-id", "", "Bind a legacy profile to this registered local machine")
	runtimeProfileUpdateCmd.Flags().String("display-name", "", "New display name")
	runtimeProfileUpdateCmd.Flags().String("command-name", "", "New executable; existing fixed arguments are kept (change them with --fixed-args)")
	runtimeProfileUpdateCmd.Flags().String("fixed-args", "", `Replace fixed launch arguments with a JSON array of strings; '[]' clears them`)
	runtimeProfileUpdateCmd.Flags().String("description", "", "New description")
	// command_name and fixed_args stay separate flags, mirroring the API fields
	// (and agent --custom-args), so the CLI never has to split a command line.
	// Changing one never touches the other.
	runtimeProfileUpdateCmd.Flags().Bool("enabled", true, "Enable or disable the profile")
	runtimeProfileUpdateCmd.Flags().String("output", "json", "Output format: table or json")
	runtimeProfileUpdateCmd.Flags().String("base-url", "", "BYOK: new OpenAI-compatible API prefix (requires rotating the API key)")
	runtimeProfileUpdateCmd.Flags().String("default-model", "", "BYOK: new default model id")
	runtimeProfileUpdateCmd.Flags().String("model-allowlist", "", "BYOK: comma-separated model allowlist; empty string clears it")
	runtimeProfileUpdateCmd.Flags().Int("max-output-tokens", 0, "BYOK: max output tokens per response")
	runtimeProfileUpdateCmd.Flags().Int("timeout-sec", 0, "BYOK: task timeout in seconds")
	runtimeProfileUpdateCmd.Flags().String("capability-level", "", "BYOK capability level: L0 or L1")
	runtimeProfileUpdateCmd.Flags().Bool("allow-private", false, "BYOK: allow private/loopback base_url hosts")
	runtimeProfileUpdateCmd.Flags().Bool("rotate-api-key-stdin", false, "BYOK: read a new API key from stdin (or set MULTICA_BYOK_API_KEY)")

	// set-path
	runtimeProfileSetPathCmd.Flags().String("path", "", "Absolute path to the executable on this machine (required)")
}

// runtimeProfilesPath builds the workspace-scoped collection path.
func runtimeProfilesPath(workspaceID string) string {
	return fmt.Sprintf("/api/workspaces/%s/runtime-profiles", workspaceID)
}

// validateProtocolFamily checks a protocol family against the canonical agent
// whitelist client-side so an obvious typo fails fast with a helpful list
// instead of an opaque server 400.
func validateProtocolFamily(family string) error {
	if !agent.IsSupportedType(family) {
		return fmt.Errorf("invalid --protocol-family %q: must be one of %s",
			family, strings.Join(agent.SupportedTypes, ", "))
	}
	return nil
}

// parseFixedArgs parses the --fixed-args flag value: a JSON array of strings,
// the same shape as `agent --custom-args`. JSON null is rejected so clearing
// is always the explicit '[]' and the request never carries fixed_args: null.
// The error is content-free for the same reason as parseCustomArgs: a
// malformed value may hold a fragment of a credential-like argument.
func parseFixedArgs(raw string) ([]string, error) {
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil || args == nil {
		return nil, errors.New(`--fixed-args must be a JSON array of strings, e.g. '["start","q36"]' ('[]' clears them)`)
	}
	return args, nil
}

func readBYOKAPIKey(cmd *cobra.Command, stdinFlag bool) (string, error) {
	if stdinFlag {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("read API key from stdin: %w", err)
		}
		key := strings.TrimSpace(string(data))
		if key == "" {
			return "", errors.New("stdin contained an empty API key")
		}
		return key, nil
	}
	key := strings.TrimSpace(os.Getenv("MULTICA_BYOK_API_KEY"))
	if key == "" {
		return "", errors.New("BYOK API key is required: set MULTICA_BYOK_API_KEY or pass --api-key-stdin (the key is never accepted as a command-line argument)")
	}
	return key, nil
}

func parseBYOKAllowlist(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// NOTE: a --visibility flag is intentionally NOT exposed in v1. The server
// forces every profile to 'workspace' because the read paths do not yet
// enforce 'private' (exposing it would leak "private" profiles). Re-add once
// creator-visibility filtering exists. Follow-up: MUL-3308.

func runRuntimeProfileList(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp struct {
		RuntimeProfiles []map[string]any `json:"runtime_profiles"`
	}
	if err := client.GetJSON(ctx, runtimeProfilesPath(workspaceID), &resp); err != nil {
		return fmt.Errorf("list runtime profiles: %w", err)
	}

	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, resp.RuntimeProfiles)
	}
	printRuntimeProfileTable(resp.RuntimeProfiles)
	return nil
}

func runRuntimeProfileCreate(cmd *cobra.Command, _ []string) error {
	family, _ := cmd.Flags().GetString("protocol-family")
	commandName, _ := cmd.Flags().GetString("command-name")
	displayName, _ := cmd.Flags().GetString("display-name")
	description, _ := cmd.Flags().GetString("description")

	runtimeType, _ := cmd.Flags().GetString("runtime-type")
	runtimeType = strings.TrimSpace(runtimeType)
	if runtimeType == "" && strings.TrimSpace(family) == "" {
		return fmt.Errorf("--runtime-type or --protocol-family is required")
	}
	if runtimeType != "" {
		resolved, ok := agent.RuntimeProtocolFamily(runtimeType)
		if !ok {
			return fmt.Errorf("unsupported --runtime-type %q", runtimeType)
		}
		if family != "" && family != resolved {
			return fmt.Errorf("--protocol-family does not match --runtime-type")
		}
		family = resolved
	}
	if strings.TrimSpace(displayName) == "" {
		return fmt.Errorf("--display-name is required")
	}
	if err := validateProtocolFamily(family); err != nil {
		return err
	}
	isBYOK := family == "openai_compatible"
	if !isBYOK && strings.TrimSpace(commandName) == "" {
		return fmt.Errorf("--command-name is required")
	}
	if isBYOK && strings.TrimSpace(commandName) != "" {
		return fmt.Errorf("--command-name must be omitted for openai_compatible runtime")
	}
	var fixedArgs []string
	if cmd.Flags().Changed("fixed-args") {
		v, _ := cmd.Flags().GetString("fixed-args")
		parsed, err := parseFixedArgs(v)
		if err != nil {
			return err
		}
		fixedArgs = parsed
	}
	var byokBody map[string]any
	if isBYOK {
		baseURL, _ := cmd.Flags().GetString("base-url")
		defaultModel, _ := cmd.Flags().GetString("default-model")
		if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(defaultModel) == "" {
			return fmt.Errorf("--base-url and --default-model are required for openai_compatible runtime")
		}
		stdinFlag, _ := cmd.Flags().GetBool("api-key-stdin")
		apiKey, err := readBYOKAPIKey(cmd, stdinFlag)
		if err != nil {
			return err
		}
		allowRaw, _ := cmd.Flags().GetString("model-allowlist")
		maxTok, _ := cmd.Flags().GetInt("max-output-tokens")
		timeoutSec, _ := cmd.Flags().GetInt("timeout-sec")
		level, _ := cmd.Flags().GetString("capability-level")
		allowPrivate, _ := cmd.Flags().GetBool("allow-private")
		byokBody = map[string]any{
			"base_url":          baseURL,
			"api_key":           apiKey,
			"default_model":     defaultModel,
			"max_output_tokens": maxTok,
			"timeout_sec":       timeoutSec,
			"capability_level":  level,
			"allow_private":     allowPrivate,
		}
		if allow := parseBYOKAllowlist(allowRaw); len(allow) > 0 {
			byokBody["model_allowlist"] = allow
		}
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	body := map[string]any{
		"display_name":    displayName,
		"protocol_family": family,
		"command_name":    commandName,
	}
	for k, v := range byokBody {
		body[k] = v
	}
	daemonID, _ := cmd.Flags().GetString("daemon-id")
	if daemonID = strings.TrimSpace(daemonID); daemonID == "" {
		daemonID = strings.TrimSpace(os.Getenv("MULTICA_DAEMON_ID"))
	}
	if daemonID == "" {
		daemonID, err = daemon.EnsureDaemonID(resolveProfile(cmd))
		if err != nil {
			return fmt.Errorf("resolve local machine: %w", err)
		}
	}
	body["daemon_id"] = daemonID
	if runtimeType != "" {
		body["runtime_type"] = runtimeType
		delete(body, "protocol_family")
	}
	if description != "" {
		body["description"] = description
	}
	if fixedArgs != nil {
		body["fixed_args"] = fixedArgs
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var profile map[string]any
	if err := client.PostJSON(ctx, runtimeProfilesPath(workspaceID), body, &profile); err != nil {
		return fmt.Errorf("create runtime profile: %w", err)
	}
	return outputRuntimeProfile(cmd, profile)
}

func runRuntimeProfileUpdate(cmd *cobra.Command, args []string) error {
	profileID := args[0]

	body := map[string]any{}
	if cmd.Flags().Changed("daemon-id") {
		v, _ := cmd.Flags().GetString("daemon-id")
		body["daemon_id"] = v
	}
	if cmd.Flags().Changed("display-name") {
		v, _ := cmd.Flags().GetString("display-name")
		body["display_name"] = v
	}
	if cmd.Flags().Changed("command-name") {
		v, _ := cmd.Flags().GetString("command-name")
		body["command_name"] = v
	}
	if cmd.Flags().Changed("fixed-args") {
		v, _ := cmd.Flags().GetString("fixed-args")
		fixedArgs, err := parseFixedArgs(v)
		if err != nil {
			return err
		}
		body["fixed_args"] = fixedArgs
	}
	if cmd.Flags().Changed("description") {
		v, _ := cmd.Flags().GetString("description")
		body["description"] = v
	}
	if cmd.Flags().Changed("enabled") {
		v, _ := cmd.Flags().GetBool("enabled")
		body["enabled"] = v
	}
	if cmd.Flags().Changed("base-url") {
		v, _ := cmd.Flags().GetString("base-url")
		body["base_url"] = v
	}
	if cmd.Flags().Changed("default-model") {
		v, _ := cmd.Flags().GetString("default-model")
		body["default_model"] = v
	}
	if cmd.Flags().Changed("model-allowlist") {
		v, _ := cmd.Flags().GetString("model-allowlist")
		body["model_allowlist"] = parseBYOKAllowlist(v)
	}
	if cmd.Flags().Changed("max-output-tokens") {
		v, _ := cmd.Flags().GetInt("max-output-tokens")
		body["max_output_tokens"] = v
	}
	if cmd.Flags().Changed("timeout-sec") {
		v, _ := cmd.Flags().GetInt("timeout-sec")
		body["timeout_sec"] = v
	}
	if cmd.Flags().Changed("capability-level") {
		v, _ := cmd.Flags().GetString("capability-level")
		body["capability_level"] = v
	}
	if cmd.Flags().Changed("allow-private") {
		v, _ := cmd.Flags().GetBool("allow-private")
		body["allow_private"] = v
	}
	if cmd.Flags().Changed("rotate-api-key-stdin") || strings.TrimSpace(os.Getenv("MULTICA_BYOK_API_KEY")) != "" {
		stdinFlag, _ := cmd.Flags().GetBool("rotate-api-key-stdin")
		apiKey, err := readBYOKAPIKey(cmd, stdinFlag)
		if err != nil {
			return err
		}
		body["api_key"] = apiKey
	}

	if len(body) == 0 {
		return fmt.Errorf("no fields to update: pass at least one of --display-name, --command-name, --fixed-args, --description, --enabled")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	path := runtimeProfilesPath(workspaceID) + "/" + profileID
	var profile map[string]any
	if err := client.PatchJSON(ctx, path, body, &profile); err != nil {
		return fmt.Errorf("update runtime profile: %w", err)
	}
	return outputRuntimeProfile(cmd, profile)
}

func runRuntimeProfileDelete(cmd *cobra.Command, args []string) error {
	profileID := args[0]

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	workspaceID, err := requireWorkspaceID(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	path := runtimeProfilesPath(workspaceID) + "/" + profileID
	if err := client.DeleteJSON(ctx, path); err != nil {
		// 409 means the server refused — usually because active agents are
		// still bound to this profile, on machines it names. Surface that
		// sentence rather than the raw response body: it already reads as
		// guidance, and it is what tells the user the blockers may be sitting
		// on a machine other than the one they were cleaning up.
		if _, msg, isConflict := serverConflictMessage(err); isConflict {
			return errors.New(msg)
		}
		var httpErr *cli.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict {
			return fmt.Errorf("cannot delete runtime profile %s: profile still has active agents bound to it", profileID)
		}
		return fmt.Errorf("delete runtime profile: %w", err)
	}
	fmt.Printf("Deleted runtime profile %s\n", profileID)
	return nil
}

func runRuntimeProfileSetPath(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile set-path"); err != nil {
		return err
	}
	profileID := args[0]
	path, _ := cmd.Flags().GetString("path")
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("--path is required")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("--path must be an absolute path, got %q", path)
	}

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}
	if cfg.ProfileCommandOverrides == nil {
		cfg.ProfileCommandOverrides = map[string]string{}
	}
	cfg.ProfileCommandOverrides[profileID] = path
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return fmt.Errorf("save CLI config: %w", err)
	}
	fmt.Printf("Pinned runtime profile %s to %s on this machine.\n", profileID, path)
	fmt.Println("Restart the daemon for the change to take effect.")
	return nil
}

func runRuntimeProfileUnsetPath(cmd *cobra.Command, args []string) error {
	if err := requireHumanLocalCommand("runtime profile unset-path"); err != nil {
		return err
	}
	profileID := args[0]

	profile := resolveProfile(cmd)
	cfg, err := cli.LoadCLIConfigForProfile(profile)
	if err != nil {
		return fmt.Errorf("load CLI config: %w", err)
	}
	if _, ok := cfg.ProfileCommandOverrides[profileID]; !ok {
		fmt.Printf("No per-machine path override set for runtime profile %s.\n", profileID)
		return nil
	}
	delete(cfg.ProfileCommandOverrides, profileID)
	if len(cfg.ProfileCommandOverrides) == 0 {
		// Normalize back to nil so the key drops out of the saved JSON.
		cfg.ProfileCommandOverrides = nil
	}
	if err := cli.SaveCLIConfigForProfile(cfg, profile); err != nil {
		return fmt.Errorf("save CLI config: %w", err)
	}
	fmt.Printf("Removed per-machine path override for runtime profile %s.\n", profileID)
	fmt.Println("Restart the daemon for the change to take effect.")
	return nil
}

// outputRuntimeProfile renders a single profile honoring --output.
func outputRuntimeProfile(cmd *cobra.Command, profile map[string]any) error {
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(os.Stdout, profile)
	}
	printRuntimeProfileTable([]map[string]any{profile})
	return nil
}

// printRuntimeProfileTable renders profiles as a stable, sorted table.
func printRuntimeProfileTable(profiles []map[string]any) {
	headers := []string{"ID", "DISPLAY_NAME", "PROTOCOL_FAMILY", "COMMAND_NAME", "FIXED_ARGS", "ENABLED"}
	rows := make([][]string, 0, len(profiles))
	for _, p := range profiles {
		rows = append(rows, []string{
			strVal(p, "id"),
			strVal(p, "display_name"),
			strVal(p, "protocol_family"),
			strVal(p, "command_name"),
			fixedArgsVal(p),
			strVal(p, "enabled"),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i][1] < rows[j][1] })
	cli.PrintTable(os.Stdout, headers, rows)
}

// fixedArgsVal renders a profile's fixed_args for the table as the same JSON
// array --fixed-args accepts, so arguments containing spaces stay unambiguous.
// An empty or missing list renders as an empty cell.
func fixedArgsVal(p map[string]any) string {
	args, _ := p["fixed_args"].([]any)
	if len(args) == 0 {
		return ""
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}
