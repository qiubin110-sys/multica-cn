"use client";

import { useEffect, useRef } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, ExternalLink, Loader2, Scan } from "@multica/ui/icons";
import { toast } from "sonner";
import { api, ApiError } from "@multica/core/api";
import type { WorkBuddyAccountStatus } from "@multica/core/types";
import { runtimeKeys } from "@multica/core/runtimes";
import { useWorkspaceId } from "@multica/core/hooks";
import { Button } from "@multica/ui/components/ui/button";
import { cn } from "@multica/ui/lib/utils";
import { useLocale, useT } from "../../i18n";

export function workbuddyAccountQueryKey(runtimeId: string) {
  return ["workbuddy-account", runtimeId] as const;
}

function isRunningState(state: WorkBuddyAccountStatus["state"] | undefined) {
  return state === "starting" || state === "waiting_scan" || state === "verifying";
}

function errorMessage(error: unknown) {
  if (error instanceof ApiError) return error.message;
  if (error instanceof Error) return error.message;
  return "";
}

/**
 * One-time official WorkBuddy web login (scan/confirm in browser). The
 * platform opens WorkBuddy's OAuth page, polls auth/token server-side, saves
 * the CLI-compatible auth file, and refreshes the points balance. Tokens are
 * never returned to the browser.
 */
export function WorkBuddyAccountCard({
  runtimeId,
  canEdit = true,
  compact = false,
}: {
  runtimeId: string;
  canEdit?: boolean;
  compact?: boolean;
}) {
  const { t } = useT("agents");
  const locale = useLocale();
  const wsId = useWorkspaceId();
  const queryClient = useQueryClient();
  const previousStateRef = useRef<WorkBuddyAccountStatus["state"] | undefined>(undefined);

  const statusQuery = useQuery({
    queryKey: workbuddyAccountQueryKey(runtimeId),
    queryFn: () => api.getWorkBuddyAccount(runtimeId),
    staleTime: 5_000,
    refetchInterval: (query) => {
      const data = query.state.data;
      if (!data) return false;
      return data.running || isRunningState(data.state) ? 1_500 : false;
    },
  });
  const status = statusQuery.data;
  const running =
    status?.running === true || isRunningState(status?.state);
  const state = status?.state ?? "idle";
  const connected =
    status?.configured === true &&
    !running &&
    state !== "failed" &&
    state !== "succeeded"
      ? true
      : state === "succeeded" && status?.configured === true;

  const loginMutation = useMutation({
    mutationFn: () => api.startWorkBuddyAccountLogin(runtimeId),
    onSuccess: (data) => {
      queryClient.setQueryData(workbuddyAccountQueryKey(runtimeId), data);
      toast.message(t(($) => $.tabs.workbuddy_account_started));
    },
    onError: (error) => {
      const detail = errorMessage(error);
      toast.error(
        detail
          ? `${t(($) => $.tabs.workbuddy_account_start_error)}：${detail}`
          : t(($) => $.tabs.workbuddy_account_start_error),
      );
      void statusQuery.refetch();
    },
  });

  useEffect(() => {
    const previous = previousStateRef.current;
    previousStateRef.current = state;
    if (state !== "succeeded") return;
    if (previous !== undefined && previous !== "succeeded") {
      toast.success(t(($) => $.tabs.workbuddy_account_success));
    }
    const refresh = () => {
      void queryClient.invalidateQueries({
        queryKey: runtimeKeys.rateLimits(runtimeId),
      });
      void queryClient.invalidateQueries({
        queryKey: runtimeKeys.rateLimitsAll(wsId),
      });
    };
    refresh();
    const timer = window.setTimeout(refresh, 2_500);
    return () => window.clearTimeout(timer);
  }, [state, queryClient, runtimeId, wsId]);

  const stateLabel = running
    ? state === "starting"
      ? t(($) => $.tabs.workbuddy_account_starting)
      : state === "verifying"
        ? t(($) => $.tabs.workbuddy_account_verifying)
        : t(($) => $.tabs.workbuddy_account_waiting)
    : state === "failed"
      ? t(($) => $.tabs.workbuddy_account_failed)
      : connected
        ? t(($) => $.tabs.workbuddy_account_connected)
        : t(($) => $.tabs.workbuddy_account_not_connected);

  const savedAtLabel = status?.saved_at
    ? t(($) => $.tabs.workbuddy_account_saved_at, {
        time: new Date(status.saved_at!).toLocaleString(locale, {
          month: "short",
          day: "numeric",
          hour: "2-digit",
          minute: "2-digit",
        }),
      })
    : "";

  const buttonLabel = running
    ? stateLabel
    : status?.configured
      ? t(($) => $.tabs.workbuddy_account_relogin)
      : t(($) => $.tabs.workbuddy_account_login);

  return (
    <div
      className={cn(
        "overflow-hidden rounded-lg border bg-card",
        compact && "shadow-none",
      )}
      data-testid="workbuddy-account-card"
    >
      <div className={cn("flex items-start gap-3", compact ? "p-3" : "p-4")}>
        <div
          className={cn(
            "flex size-9 shrink-0 items-center justify-center rounded-full border",
            connected
              ? "border-success/30 bg-success/10 text-success"
              : "bg-muted text-muted-foreground",
          )}
          aria-hidden="true"
        >
          {connected ? (
            <CheckCircle2 className="size-4" />
          ) : running ? (
            <Loader2 className="size-4 animate-spin motion-reduce:animate-none" />
          ) : (
            <Scan className="size-4" />
          )}
        </div>
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h3 className="text-body font-medium">
              {t(($) => $.tabs.workbuddy_account_title)}
            </h3>
            <span
              className={cn(
                "inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-caption",
                connected
                  ? "border-success/30 bg-success/10 text-success"
                  : state === "failed"
                    ? "border-destructive/30 bg-destructive/10 text-destructive"
                    : running
                      ? "border-warning/30 bg-warning/10 text-warning"
                      : "text-muted-foreground",
              )}
            >
              <span
                className={cn(
                  "size-1.5 rounded-full",
                  connected
                    ? "bg-success"
                    : state === "failed"
                      ? "bg-destructive"
                      : running
                        ? "animate-pulse bg-warning motion-reduce:animate-none"
                        : "bg-muted-foreground",
                )}
                aria-hidden="true"
              />
              {stateLabel}
            </span>
          </div>
          <p className="text-caption leading-5 text-muted-foreground">
            {t(($) => $.tabs.workbuddy_account_desc)}
          </p>
        </div>
      </div>

      {running ? (
        <div className="border-t bg-muted/30 px-4 py-3 text-caption leading-5 text-muted-foreground">
          <p className="text-foreground">
            {status?.message || t(($) => $.tabs.workbuddy_account_waiting)}
          </p>
          <p className="mt-0.5">{t(($) => $.tabs.workbuddy_account_running_hint)}</p>
          {status?.login_url ? (
            <a
              href={status.login_url}
              target="_blank"
              rel="noreferrer"
              className="mt-1 inline-flex items-center gap-1 text-primary underline underline-offset-2"
            >
              {t(($) => $.tabs.workbuddy_account_open_link)}
              <ExternalLink className="size-3" aria-hidden="true" />
            </a>
          ) : null}
        </div>
      ) : null}

      {state === "failed" && status?.message ? (
        <div className="border-t bg-destructive/5 px-4 py-2.5 text-caption leading-5 text-destructive">
          {status.message}
        </div>
      ) : null}

      {statusQuery.isError ? (
        <div className="border-t bg-destructive/5 px-4 py-2.5 text-caption text-destructive">
          {t(($) => $.tabs.workbuddy_account_read_error)}
          {errorMessage(statusQuery.error)
            ? `：${errorMessage(statusQuery.error)}`
            : ""}
        </div>
      ) : null}

      <div className="flex flex-wrap items-center justify-between gap-3 border-t px-4 py-3">
        <p className="min-w-0 flex-1 text-caption leading-5 text-muted-foreground">
          {savedAtLabel ? `${savedAtLabel} · ` : ""}
          {canEdit
            ? t(($) => $.tabs.workbuddy_account_hint)
            : t(($) => $.tabs.workbuddy_account_no_permission)}
        </p>
        {canEdit ? (
          <Button
            type="button"
            size="sm"
            variant={connected ? "outline" : "default"}
            disabled={running || loginMutation.isPending}
            onClick={() => loginMutation.mutate()}
          >
            {running || loginMutation.isPending ? (
              <Loader2 className="animate-spin motion-reduce:animate-none" />
            ) : (
              <Scan />
            )}
            {buttonLabel}
          </Button>
        ) : null}
      </div>
    </div>
  );
}