package vpnconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultProxyURL is only a fallback placeholder for a local mixed inbound.
// Users are expected to point ProxyURL at whatever proxy port their own VPN
// client exposes.
const DefaultProxyURL = "http://127.0.0.1:10808"

// Config is the machine-local VPN integration configuration edited from the
// Settings → VPN Proxy page. It deliberately lives outside the database:
// the executable path belongs to the computer running the daemon, not to a
// workspace or user account.
type Config struct {
	Enabled        bool   `json:"enabled"`
	ExecutablePath string `json:"executable_path"`
	ProxyURL       string `json:"proxy_url"`
}

// Endpoint is a parsed local proxy URL.
type Endpoint struct {
	Scheme string
	Host   string
	Port   int
	URL    string
}

// Path returns the config file location. MULTICA_VPN_CONFIG lets deployments
// keep the file somewhere else; by default it is ~/.multica/vpn.json.
func Path() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_VPN_CONFIG")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(os.TempDir(), "multica-vpn.json")
	}
	return filepath.Join(home, ".multica", "vpn.json")
}

// Default returns the unconfigured state: local VPN gating is off until the
// user enables it in Settings and supplies their own VPN client path.
func Default() Config {
	return Config{
		Enabled:        false,
		ExecutablePath: "",
		ProxyURL:       DefaultProxyURL,
	}
}

// Load reads the config file. exists is false (and a default config returned)
// when the file has not been created yet.
func Load() (cfg Config, exists bool, err error) {
	path := Path()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), false, nil
	}
	if err != nil {
		return Default(), false, err
	}
	cfg = Default()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Default(), true, fmt.Errorf("invalid VPN config JSON: %w", err)
	}
	cfg.ExecutablePath = strings.TrimSpace(cfg.ExecutablePath)
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)
	if cfg.ProxyURL == "" {
		cfg.ProxyURL = DefaultProxyURL
	}
	return cfg, true, nil
}

// Save writes the config atomically with owner-only permissions.
func Save(cfg Config) error {
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".vpn-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ParseProxy accepts a proxy URL (or a bare host:port, treated as http) and
// returns a normalized endpoint. Only http/https/socks5/socks5h are accepted.
func ParseProxy(raw string) (Endpoint, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Endpoint{}, errors.New("代理地址不能为空")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Endpoint{}, fmt.Errorf("代理地址格式不正确：%w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return Endpoint{}, fmt.Errorf("代理协议仅支持 http、https、socks5，当前为 %q", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return Endpoint{}, errors.New("代理地址缺少主机名")
	}
	if p := u.EscapedPath(); p != "" && p != "/" {
		return Endpoint{}, errors.New("代理地址不要包含路径")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return Endpoint{}, errors.New("代理地址不要包含查询参数或片段")
	}
	port := 0
	if ps := u.Port(); ps != "" {
		n, convErr := strconv.Atoi(ps)
		if convErr != nil || n < 1 || n > 65535 {
			return Endpoint{}, errors.New("代理端口必须是 1-65535 之间的数字")
		}
		port = n
	}
	if port == 0 {
		switch scheme {
		case "http":
			port = 80
		case "https":
			port = 443
		default:
			port = 1080
		}
	}
	normalized := scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
	return Endpoint{Scheme: scheme, Host: host, Port: port, URL: normalized}, nil
}

// Normalize validates user-editable fields and returns the canonical config.
func Normalize(cfg Config) (Config, error) {
	cfg.ExecutablePath = strings.TrimSpace(cfg.ExecutablePath)
	cfg.ExecutablePath = strings.Trim(cfg.ExecutablePath, "\"")
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)

	if cfg.ExecutablePath != "" {
		if !filepath.IsAbs(cfg.ExecutablePath) {
			return Config{}, errors.New("VPN 启动路径必须是完整绝对路径")
		}
		info, err := os.Stat(cfg.ExecutablePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return Config{}, errors.New("指定的 VPN 启动程序不存在，请检查路径")
			}
			return Config{}, fmt.Errorf("无法访问 VPN 启动程序：%w", err)
		}
		if info.IsDir() {
			return Config{}, errors.New("VPN 启动路径指向了文件夹，请选择可执行文件")
		}
	}

	ep, err := ParseProxy(cfg.ProxyURL)
	if err != nil {
		return Config{}, err
	}
	cfg.ProxyURL = ep.URL
	return cfg, nil
}
