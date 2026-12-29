package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/multica-ai/multica/server/internal/vpnconfig"
)

// LocalVPNSettings is the JSON payload used by the Settings → VPN Proxy page.
// These values configure the computer that runs the daemon, not the workspace.
type LocalVPNSettings struct {
	Enabled        bool   `json:"enabled"`
	DisplayName    string `json:"display_name"`
	ExecutablePath string `json:"executable_path"`
	ProxyURL       string `json:"proxy_url"`
}

// LocalVPNStatus adds live checks to the persisted config so the page can show
// whether the executable exists and whether the proxy listener is reachable.
type LocalVPNStatus struct {
	LocalVPNSettings
	ConfigPath       string `json:"config_path"`
	ExecutableExists bool   `json:"executable_exists"`
	ProxyReachable   bool   `json:"proxy_reachable"`
	ProxyScheme      string `json:"proxy_scheme"`
	ProxyHost        string `json:"proxy_host"`
	ProxyPort        int    `json:"proxy_port"`
}

func localVPNStatus(cfg vpnconfig.Config, configPath string) LocalVPNStatus {
	st := LocalVPNStatus{
		LocalVPNSettings: LocalVPNSettings{
			Enabled:        cfg.Enabled,
			DisplayName:    cfg.DisplayName,
			ExecutablePath: cfg.ExecutablePath,
			ProxyURL:       cfg.ProxyURL,
		},
		ConfigPath: configPath,
	}
	if cfg.ExecutablePath != "" {
		if info, err := os.Stat(cfg.ExecutablePath); err == nil && !info.IsDir() {
			st.ExecutableExists = true
		}
	}
	if ep, err := vpnconfig.ParseProxy(cfg.ProxyURL); err == nil {
		st.ProxyScheme = ep.Scheme
		st.ProxyHost = ep.Host
		st.ProxyPort = ep.Port
		st.ProxyReachable = localVPNPortUp(ep.Host, ep.Port)
	}
	return st
}

func localVPNPortUp(host string, port int) bool {
	if host == "" || port <= 0 {
		return false
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (h *Handler) GetLocalVPNSettings(w http.ResponseWriter, r *http.Request) {
	cfg, _, err := vpnconfig.Load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取本地 VPN 配置失败：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, localVPNStatus(cfg, vpnconfig.Path()))
}

func (h *Handler) UpdateLocalVPNSettings(w http.ResponseWriter, r *http.Request) {
	var req LocalVPNSettings
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	normalized, err := vpnconfig.Normalize(vpnconfig.Config{
		Enabled:        req.Enabled,
		DisplayName:    req.DisplayName,
		ExecutablePath: req.ExecutablePath,
		ProxyURL:       req.ProxyURL,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := vpnconfig.Save(normalized); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("保存本地 VPN 配置失败：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, localVPNStatus(normalized, vpnconfig.Path()))
}

func (h *Handler) StartLocalVPN(w http.ResponseWriter, r *http.Request) {
	cfg, _, err := vpnconfig.Load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取本地 VPN 配置失败：%v", err))
		return
	}
	cfg, err = vpnconfig.Normalize(cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	status := localVPNStatus(cfg, vpnconfig.Path())
	if status.ProxyReachable {
		writeJSON(w, http.StatusOK, status)
		return
	}
	if cfg.ExecutablePath == "" {
		writeError(w, http.StatusBadRequest, "请先配置 VPN 启动程序路径")
		return
	}
	cmd := localVPNLaunchCommand(cfg.ExecutablePath)
	cmd.Dir = filepath.Dir(cfg.ExecutablePath)
	if err := cmd.Start(); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("启动 VPN 客户端失败：%v", err))
		return
	}
	go func() { _ = cmd.Wait() }()

	deadline := time.Now().Add(45 * time.Second)
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		if localVPNStatus(cfg, vpnconfig.Path()).ProxyReachable {
			writeJSON(w, http.StatusOK, localVPNStatus(cfg, vpnconfig.Path()))
			return
		}
		if time.Now().After(deadline) {
			writeError(w, http.StatusGatewayTimeout, "VPN 客户端已启动，但代理地址在 45 秒内未就绪；请检查代理地址与客户端设置")
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *Handler) StopLocalVPN(w http.ResponseWriter, r *http.Request) {
	cfg, _, err := vpnconfig.Load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("读取本地 VPN 配置失败：%v", err))
		return
	}
	status := localVPNStatus(cfg, vpnconfig.Path())
	if !status.ProxyReachable {
		writeJSON(w, http.StatusOK, status)
		return
	}
	if strings.TrimSpace(cfg.ExecutablePath) == "" {
		writeError(w, http.StatusBadRequest, "未配置 VPN 启动程序路径，无法定位要停止的 VPN 进程")
		return
	}
	localVPNStopProcess(cfg.ExecutablePath)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		status = localVPNStatus(cfg, vpnconfig.Path())
		if !status.ProxyReachable {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	writeJSON(w, http.StatusOK, localVPNStatus(cfg, vpnconfig.Path()))
}

func (h *Handler) BrowseLocalVPNExecutable(w http.ResponseWriter, r *http.Request) {
	path, err := pickLocalVPNExecutable()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotImplemented, "当前环境无法打开文件选择框，请手动填写 VPN 程序路径")
			return
		}
		writeError(w, http.StatusBadRequest, fmt.Sprintf("选择文件失败：%v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path})
}

func localVPNLaunchCommand(exe string) *exec.Cmd {
	ext := strings.ToLower(filepath.Ext(exe))
	if runtime.GOOS == "windows" && (ext == ".cmd" || ext == ".bat") {
		// Batch entry points (some VPN clients ship a .cmd launcher) need cmd.exe.
		return exec.Command("cmd.exe", "/c", exe)
	}
	return exec.Command(exe)
}

func localVPNStopProcess(exe string) {
	base := filepath.Base(exe)
	if runtime.GOOS == "windows" {
		// /T also terminates helper/core processes spawned by the VPN client.
		_ = exec.Command("taskkill", "/IM", base, "/T", "/F").Run()
		// Do not leave the Windows system proxy pointing at a dead listener.
		_ = exec.Command("reg", "add",
			`HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`,
			"/v", "ProxyEnable", "/t", "REG_DWORD", "/d", "0", "/f").Run()
		return
	}
	_ = exec.Command("pkill", "-f", exe).Run()
}
