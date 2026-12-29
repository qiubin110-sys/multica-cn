"use client";

import { useCallback, useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { AlertCircle, FolderOpen, Play, RefreshCw, Square } from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import { Input } from "@multica/ui/components/ui/input";
import { Switch } from "@multica/ui/components/ui/switch";
import { useCurrentWorkspace } from "@multica/core/paths";
import {
  api,
  type LocalVPNSettings,
  type LocalVPNStatus,
} from "@multica/core/api";
import { cn } from "@multica/ui/lib/utils";
import { useLocale } from "../../i18n";
import {
  SettingsCard,
  SettingsRow,
  SettingsSection,
  SettingsTab,
} from "./settings-layout";

const COPY = {
  zh: {
    title: "VPN 代理",
    intro:
      "配置这台电脑上的本地 VPN 客户端。配置保存在本机用户目录，不会影响工作区其他成员；保存后无需重启服务即可生效。",
    enable_label: "启用本地 VPN 门控",
    enable_desc:
      "开启后，海外运行时（Codex / Grok / Antigravity / Muse）仅在本机 VPN 代理可连通且上游探测通过时上线；关闭后这些运行时按普通直连探活。",
    status_title: "当前状态",
    proxy_online: "代理在线",
    proxy_offline: "代理离线",
    proxy_disabled: "代理未启用",
    exe_found: "启动程序已找到",
    exe_missing: "未找到启动程序",
    exe_unset: "未配置启动程序",
    config_path: "配置文件",
    refresh: "刷新状态",
    name_title: "VPN 名称",
    name_desc: "用于本页状态和右下角托盘菜单显示；留空时自动使用启动程序文件名。",
    name_label: "显示名称",
    name_placeholder: "例如：我的 VPN",
    launch_title: "VPN 软件启动路径",
    launch_desc:
      "选择你自己的 VPN 客户端可执行文件（.exe / .cmd / .bat）。保存后可在本页直接启动或停止 VPN，托盘菜单的本地 VPN 开关也会使用这个路径。",
    launch_label: "启动程序路径",
    launch_placeholder: "例如：C:\\Program Files\\YourVPN\\YourVPN.exe",
    browse: "浏览…",
    browse_hint: "点击“浏览…”会在运行 Multica 的电脑上打开文件选择框；也可以直接粘贴完整路径。",
    proxy_title: "本地代理地址",
    proxy_label: "代理地址",
    proxy_placeholder: "http://127.0.0.1:<端口>",
    proxy_desc:
      "填写 VPN 客户端暴露的本地 HTTP / SOCKS5 代理地址与端口，按你的客户端实际设置填写。",
    actions_title: "VPN 控制",
    actions_desc:
      "启动 VPN 会拉起上面配置的客户端并等待代理端口就绪；停止 VPN 会结束该客户端及其子进程，并关闭 Windows 系统代理开关。",
    start: "启动 VPN",
    starting: "正在启动…",
    stop: "停止 VPN",
    stopping: "正在停止…",
    save: "保存配置",
    saving: "保存中…",
    saved: "VPN 代理配置已保存",
    save_failed: "保存失败",
    start_failed: "启动失败",
    stop_failed: "停止失败",
    browse_failed: "打开文件选择框失败",
    load_failed: "读取本地 VPN 配置失败",
    retry: "重试",
    loading: "正在读取配置…",
    disabled_hint: "门控已关闭，当前不会因为 VPN 状态影响海外运行时上线。",
    dirty: "有未保存的修改",
    restart_note: "保存后守护进程会自动读取新配置；若修改了代理地址，将在下一次探测时生效。",
  },
  en: {
    title: "VPN Proxy",
    intro:
      "Configure the local VPN client on this computer. Settings are stored in your local user profile, shared only on this host, and apply without restarting services.",
    enable_label: "Enable local VPN gate",
    enable_desc:
      "When enabled, overseas runtimes (Codex / Grok / Antigravity / Muse) only come online after the local VPN proxy is reachable and upstream probes pass. When disabled, they probe directly.",
    status_title: "Current status",
    proxy_online: "Proxy online",
    proxy_offline: "Proxy offline",
    proxy_disabled: "Proxy disabled",
    exe_found: "Executable found",
    exe_missing: "Executable missing",
    exe_unset: "No executable configured",
    config_path: "Config file",
    refresh: "Refresh",
    name_title: "VPN name",
    name_desc: "Shown on this page and in the tray menu; when empty, the executable filename is used.",
    name_label: "Display name",
    name_placeholder: "e.g. My VPN",
    launch_title: "VPN executable path",
    launch_desc:
      "Choose your own VPN client executable (.exe / .cmd / .bat). Once saved you can start or stop the VPN from this page, and the tray local-VPN toggle uses the same path.",
    launch_label: "Executable path",
    launch_placeholder: "e.g. C:\\Program Files\\YourVPN\\YourVPN.exe",
    browse: "Browse…",
    browse_hint: "“Browse…” opens a file picker on the computer running Multica; you can also paste an absolute path.",
    proxy_title: "Local proxy address",
    proxy_label: "Proxy URL",
    proxy_placeholder: "http://127.0.0.1:<port>",
    proxy_desc:
      "Enter the local HTTP / SOCKS5 proxy address and port exposed by your VPN client, using whatever your client actually listens on.",
    actions_title: "VPN control",
    actions_desc:
      "Start launches the configured client and waits for its proxy port. Stop terminates the client and its child processes and clears the Windows system proxy flag.",
    start: "Start VPN",
    starting: "Starting…",
    stop: "Stop VPN",
    stopping: "Stopping…",
    save: "Save settings",
    saving: "Saving…",
    saved: "VPN proxy settings saved",
    save_failed: "Save failed",
    start_failed: "Start failed",
    stop_failed: "Stop failed",
    browse_failed: "Could not open file picker",
    load_failed: "Could not load local VPN settings",
    retry: "Retry",
    loading: "Loading settings…",
    disabled_hint: "The gate is off, so VPN state does not affect overseas runtime availability.",
    dirty: "Unsaved changes",
    restart_note: "The daemon reloads saved settings automatically; a changed proxy address takes effect on the next probe.",
  },
} as const;

function errorMessage(err: unknown): string {
  if (err instanceof Error && err.message) return err.message;
  return String(err);
}

export function VpnSettingsTab() {
  const locale = useLocale();
  const copy = locale.startsWith("zh") ? COPY.zh : COPY.en;
  const workspace = useCurrentWorkspace();
  const workspaceId = workspace?.id ?? "";
  const queryClient = useQueryClient();
  const queryKey = ["local-vpn", workspaceId] as const;

  const query = useQuery({
    queryKey,
    queryFn: () => api.getLocalVPNSettings(workspaceId),
    enabled: Boolean(workspaceId),
    retry: false,
    refetchInterval: 5000,
  });

  const data = query.data;
  const [form, setForm] = useState<LocalVPNSettings>({
    enabled: false,
    display_name: "",
    executable_path: "",
    proxy_url: "",
  });
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [busy, setBusy] = useState<"start" | "stop" | "browse" | "refresh" | null>(null);

  useEffect(() => {
    if (!data) return;
    if (!dirty) {
      setForm({
        enabled: data.enabled,
        display_name: data.display_name ?? "",
        executable_path: data.executable_path,
        proxy_url: data.proxy_url,
      });
    }
    // Only re-sync when the server copy changes or dirty flips back to false.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [data, dirty]);

  const updateForm = useCallback((patch: Partial<LocalVPNSettings>) => {
    setForm((prev) => ({ ...prev, ...patch }));
    setDirty(true);
  }, []);

  const persist = useCallback(async (): Promise<LocalVPNStatus | null> => {
    if (!workspaceId) return null;
    setSaving(true);
    try {
      const next = await api.updateLocalVPNSettings(workspaceId, form);
      queryClient.setQueryData(queryKey, next);
      setForm({
        enabled: next.enabled,
        display_name: next.display_name ?? "",
        executable_path: next.executable_path,
        proxy_url: next.proxy_url,
      });
      setDirty(false);
      return next;
    } catch (err) {
      toast.error(`${copy.save_failed}：${errorMessage(err)}`);
      return null;
    } finally {
      setSaving(false);
    }
  }, [copy.save_failed, form, queryClient, queryKey, workspaceId]);

  const handleSave = useCallback(async () => {
    const next = await persist();
    if (next) toast.success(copy.saved);
  }, [copy.saved, persist]);

  const handleRefresh = useCallback(async () => {
    setBusy("refresh");
    try {
      await query.refetch();
    } finally {
      setBusy(null);
    }
  }, [query]);

  const handleBrowse = useCallback(async () => {
    if (!workspaceId) return;
    setBusy("browse");
    try {
      const res = await api.browseLocalVPNExecutable(workspaceId);
      if (res.path) {
        updateForm({ executable_path: res.path });
      }
    } catch (err) {
      toast.error(`${copy.browse_failed}：${errorMessage(err)}`);
    } finally {
      setBusy(null);
    }
  }, [copy.browse_failed, updateForm, workspaceId]);

  const handleStart = useCallback(async () => {
    if (!workspaceId) return;
    setBusy("start");
    try {
      if (dirty) {
        const saved = await persist();
        if (!saved) return;
      }
      const next = await api.startLocalVPN(workspaceId);
      queryClient.setQueryData(queryKey, next);
      if (next.proxy_reachable) {
        toast.success(copy.proxy_online);
      }
    } catch (err) {
      toast.error(`${copy.start_failed}：${errorMessage(err)}`);
      await query.refetch();
    } finally {
      setBusy(null);
    }
  }, [copy.proxy_online, copy.start_failed, dirty, persist, query, queryClient, queryKey, workspaceId]);

  const handleStop = useCallback(async () => {
    if (!workspaceId) return;
    setBusy("stop");
    try {
      if (dirty) {
        const saved = await persist();
        if (!saved) return;
      }
      const next = await api.stopLocalVPN(workspaceId);
      queryClient.setQueryData(queryKey, next);
      if (!next.proxy_reachable) {
        toast.success(copy.proxy_offline);
      }
    } catch (err) {
      toast.error(`${copy.stop_failed}：${errorMessage(err)}`);
      await query.refetch();
    } finally {
      setBusy(null);
    }
  }, [copy.proxy_offline, copy.stop_failed, dirty, persist, query, queryClient, queryKey, workspaceId]);

  const proxyOnline = Boolean(data?.proxy_reachable);
  const enabled = form.enabled;
  const disabled = saving || busy !== null;

  return (
    <SettingsTab title={copy.title} scope="device">
      <SettingsSection>
        <SettingsCard>
          <SettingsRow
            anchor="vpn-enabled"
            label={copy.enable_label}
            description={copy.enable_desc}
          >
            <Switch
              checked={enabled}
              onCheckedChange={(checked) => updateForm({ enabled: checked })}
              aria-label={copy.enable_label}
            />
          </SettingsRow>
          <div className="space-y-3 px-4 py-3" data-slot="vpn-status">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="text-label font-medium text-foreground">{copy.status_title}</div>
              <Button
                type="button"
                variant="ghost"
                size="xs"
                disabled={busy !== null}
                onClick={() => void handleRefresh()}
              >
                <RefreshCw className={cn("size-3.5", busy === "refresh" && "animate-spin")} aria-hidden="true" />
                {copy.refresh}
              </Button>
            </div>
            {query.isLoading ? (
              <div className="text-caption text-muted-foreground">{copy.loading}</div>
            ) : query.isError ? (
              <div role="alert" className="flex items-center justify-between gap-3 rounded-lg bg-destructive/10 px-3 py-2 text-caption text-destructive">
                <span className="flex min-w-0 items-center gap-2">
                  <AlertCircle className="size-4 shrink-0" aria-hidden="true" />
                  <span className="min-w-0 break-words">
                    {copy.load_failed}：{errorMessage(query.error)}
                  </span>
                </span>
                <Button type="button" size="xs" variant="outline" onClick={() => void handleRefresh()}>
                  {copy.retry}
                </Button>
              </div>
            ) : data ? (
              <>
                <div className="flex flex-wrap items-center gap-2 text-caption">
                  <StatusPill
                    tone={proxyOnline ? "ok" : "muted"}
                    label={
                      !data.enabled
                        ? copy.proxy_disabled
                        : proxyOnline
                          ? copy.proxy_online
                          : copy.proxy_offline
                    }
                  />
                  <StatusPill
                    tone={
                      data.executable_path
                        ? data.executable_exists
                          ? "ok"
                          : "warn"
                        : "muted"
                    }
                    label={
                      !data.executable_path
                        ? copy.exe_unset
                        : data.executable_exists
                          ? copy.exe_found
                          : copy.exe_missing
                    }
                  />
                  <span className="break-all font-mono text-[11px] text-muted-foreground">
                    {data.proxy_host && data.proxy_port ? `${data.proxy_host}:${data.proxy_port}` : "—"}
                  </span>
                </div>
                <div className="break-all text-[11px] leading-5 text-muted-foreground">
                  {copy.config_path}：<span className="font-mono">{data.config_path}</span>
                </div>
                {!enabled ? (
                  <div className="text-caption text-muted-foreground">{copy.disabled_hint}</div>
                ) : null}
              </>
            ) : null}
          </div>
        </SettingsCard>
      </SettingsSection>

      <SettingsSection
        title={copy.name_title}
        description={copy.name_desc}
        anchor="vpn-name"
      >
        <SettingsCard>
          <div className="space-y-2 px-4 py-4">
            <label htmlFor="vpn-display-name" className="text-label font-medium text-foreground">
              {copy.name_label}
            </label>
            <Input
              id="vpn-display-name"
              type="text"
              spellCheck={false}
              autoComplete="off"
              value={form.display_name}
              onChange={(event) => updateForm({ display_name: event.target.value })}
              placeholder={copy.name_placeholder}
              className="text-caption"
            />
          </div>
        </SettingsCard>
      </SettingsSection>

      <SettingsSection
        title={copy.launch_title}
        description={copy.launch_desc}
        anchor="vpn-launch"
      >
        <SettingsCard>
          <div className="space-y-2 px-4 py-4">
            <label htmlFor="vpn-executable-path" className="text-label font-medium text-foreground">
              {copy.launch_label}
            </label>
            <div className="flex flex-col gap-2 sm:flex-row">
              <Input
                id="vpn-executable-path"
                type="text"
                spellCheck={false}
                autoComplete="off"
                value={form.executable_path}
                onChange={(event) => updateForm({ executable_path: event.target.value })}
                placeholder={copy.launch_placeholder}
                className="font-mono text-caption"
              />
              <Button
                type="button"
                variant="outline"
                className="shrink-0"
                disabled={disabled}
                onClick={() => void handleBrowse()}
              >
                <FolderOpen className="size-4" aria-hidden="true" />
                {busy === "browse" ? copy.loading : copy.browse}
              </Button>
            </div>
            <p className="text-caption leading-5 text-muted-foreground">{copy.browse_hint}</p>
          </div>
        </SettingsCard>
      </SettingsSection>

      <SettingsSection
        title={copy.proxy_title}
        description={copy.proxy_desc}
        anchor="vpn-proxy"
      >
        <SettingsCard>
          <div className="space-y-2 px-4 py-4">
            <label htmlFor="vpn-proxy-url" className="text-label font-medium text-foreground">
              {copy.proxy_label}
            </label>
            <Input
              id="vpn-proxy-url"
              type="text"
              spellCheck={false}
              autoComplete="off"
              value={form.proxy_url}
              onChange={(event) => updateForm({ proxy_url: event.target.value })}
              placeholder={copy.proxy_placeholder}
              className="font-mono text-caption"
            />
          </div>
        </SettingsCard>
      </SettingsSection>

      <SettingsSection
        title={copy.actions_title}
        description={copy.actions_desc}
        anchor="vpn-actions"
      >
        <SettingsCard>
          <div className="flex flex-wrap items-center justify-between gap-3 px-4 py-4">
            <div className="flex flex-wrap items-center gap-2">
              <Button
                type="button"
                variant="outline"
                disabled={disabled || !form.executable_path || proxyOnline}
                onClick={() => void handleStart()}
              >
                <Play className="size-4" aria-hidden="true" />
                {busy === "start" ? copy.starting : copy.start}
              </Button>
              <Button
                type="button"
                variant="outline"
                disabled={disabled || !proxyOnline}
                onClick={() => void handleStop()}
              >
                <Square className="size-4" aria-hidden="true" />
                {busy === "stop" ? copy.stopping : copy.stop}
              </Button>
            </div>
            <div className="flex items-center gap-3">
              {dirty ? (
                <span className="text-caption text-muted-foreground">{copy.dirty}</span>
              ) : null}
              <Button
                type="button"
                disabled={disabled || !dirty}
                onClick={() => void handleSave()}
              >
                {saving ? copy.saving : copy.save}
              </Button>
            </div>
          </div>
        </SettingsCard>
        <p className="px-1 text-caption leading-5 text-muted-foreground">{copy.restart_note}</p>
      </SettingsSection>
    </SettingsTab>
  );
}

function StatusPill({
  tone,
  label,
}: {
  tone: "ok" | "warn" | "muted";
  label: string;
}) {
  return (
    <span
      className={cn(
        "inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] leading-4",
        tone === "ok" &&
          "border-emerald-500/30 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400",
        tone === "warn" &&
          "border-amber-500/30 bg-amber-500/10 text-amber-700 dark:text-amber-400",
        tone === "muted" &&
          "border-surface-border bg-muted/50 text-muted-foreground",
      )}
    >
      <span
        aria-hidden="true"
        className={cn(
          "size-1.5 rounded-full",
          tone === "ok" && "bg-emerald-500",
          tone === "warn" && "bg-amber-500",
          tone === "muted" && "bg-muted-foreground/60",
        )}
      />
      {label}
    </span>
  );
}