"use client";

import * as React from "react";

import Link from "next/link";

import {
  CheckIcon,
  ChevronDownIcon,
  ChevronRightIcon,
  RefreshCwIcon,
  ShieldAlertIcon,
  SparklesIcon,
  Trash2Icon,
  XIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { api } from "@/lib/api";
import { startSmartPoll } from "@/lib/poll";
import type { PendingScopeRow, PendingScopeSummary } from "@/lib/types";
import { cn } from "@/lib/utils";

const PENDING_KIND_LABELS: Record<string, string> = {
  cidr: "网段",
  root_domain: "根域",
  subdomain: "子域",
  ip: "IP",
};

const PENDING_SOURCE_LABELS: Record<string, string> = {
  planner: "Planner 申请",
  auto_guard: "归属校验 /24",
  recon_cidr: "被动侦察 /24",
};

export function isNoisePendingRow(row: PendingScopeRow): boolean {
  if (row.source === "auto_guard" || row.source === "recon_cidr") return true;
  if (row.source === "planner") return false;
  const r = (row.reason ?? "").trim();
  return r === "自动入范围时被归属校验拦下" || r === "侦察发现范围外网段";
}

function fmtShortTime(value?: string): string {
  if (!value) return "—";
  return new Date(value).toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  });
}

interface PendingScopePanelProps {
  taskId?: string;
  onChanged?: () => void;
  hideWhenEmpty?: boolean;
  className?: string;
}

export function PendingScopePanel({
  taskId,
  onChanged,
  hideWhenEmpty = false,
  className,
}: PendingScopePanelProps) {
  const [rows, setRows] = React.useState<PendingScopeRow[]>([]);
  const [summary, setSummary] = React.useState<PendingScopeSummary>({ total: 0, planner: 0, auto_noise: 0 });
  const [loading, setLoading] = React.useState(true);
  const [refreshing, setRefreshing] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [busyId, setBusyId] = React.useState<number | null>(null);
  const [batchBusy, setBatchBusy] = React.useState(false);
  const [selected, setSelected] = React.useState<Set<number>>(() => new Set());
  const [noiseOpen, setNoiseOpen] = React.useState(false);
  const [expandedReason, setExpandedReason] = React.useState<Set<number>>(() => new Set());

  const load = React.useCallback(
    async (manual = false) => {
      if (manual) setRefreshing(true);
      try {
        const resp = taskId
          ? await api.pendingScope(taskId, false)
          : await api.pendingScopeGlobal({ limit: 200 });
        const list = resp.pending ?? [];
        setRows(list);
        if (resp.summary) {
          setSummary(resp.summary);
        } else {
          const noiseCount = list.filter(isNoisePendingRow).length;
          setSummary({ total: list.length, planner: list.length - noiseCount, auto_noise: noiseCount });
        }
        setSelected((prev) => {
          if (prev.size === 0) return prev;
          const valid = new Set(list.map((r) => r.id));
          const next = new Set<number>();
          for (const id of prev) {
            if (valid.has(id)) next.add(id);
          }
          return next;
        });
        setErr("");
      } catch (e) {
        setErr(e instanceof Error ? e.message : "加载待授权范围失败");
      } finally {
        setLoading(false);
        setRefreshing(false);
      }
    },
    [taskId],
  );

  React.useEffect(() => {
    return startSmartPoll(() => load(false), 5000);
  }, [load]);

  const plannerRows = React.useMemo(() => rows.filter((r) => !isNoisePendingRow(r)), [rows]);
  const noiseRows = React.useMemo(() => rows.filter(isNoisePendingRow), [rows]);

  const toggleSelect = (id: number) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const selectedPlannerIds = React.useMemo(
    () => plannerRows.filter((r) => selected.has(r.id)).map((r) => r.id),
    [plannerRows, selected],
  );

  const allPlannerSelected = plannerRows.length > 0 && selectedPlannerIds.length === plannerRows.length;

  const toggleSelectAllPlanner = () => {
    if (allPlannerSelected) {
      setSelected((prev) => {
        const next = new Set(prev);
        for (const r of plannerRows) next.delete(r.id);
        return next;
      });
    } else {
      setSelected((prev) => {
        const next = new Set(prev);
        for (const r of plannerRows) next.add(r.id);
        return next;
      });
    }
  };

  const decideOne = async (row: PendingScopeRow, action: "approve" | "dismiss") => {
    setBusyId(row.id);
    setErr("");
    try {
      await api.decidePendingScope(row.id, action);
      toast.success(action === "approve" ? `已批准 ${row.value} 并唤醒 Planner` : `已驳回 ${row.value}`);
      await load(true);
      onChanged?.();
    } catch (e) {
      const msg = e instanceof Error ? e.message : "操作失败";
      setErr(msg);
      toast.error(msg);
    } finally {
      setBusyId(null);
    }
  };

  const decideBatch = async (ids: number[], action: "approve" | "dismiss") => {
    if (ids.length === 0) return;
    setBatchBusy(true);
    setErr("");
    try {
      const resp = await api.decidePendingScopeBatch({ ids, action });
      toast.success(
        action === "approve"
          ? `已批量批准 ${resp.updated} 条范围并唤醒 Planner`
          : `已批量驳回 ${resp.updated} 条申请`,
      );
      setSelected(new Set());
      await load(true);
      onChanged?.();
    } catch (e) {
      const msg = e instanceof Error ? e.message : "批量操作失败";
      setErr(msg);
      toast.error(msg);
    } finally {
      setBatchBusy(false);
    }
  };

  const dismissAllNoise = async () => {
    setBatchBusy(true);
    setErr("");
    try {
      const parsedTaskId = taskId ? Number(taskId) : undefined;
      const resp = await api.decidePendingScopeBatch({
        action: "dismiss",
        source: "noise",
        task_id: parsedTaskId && Number.isFinite(parsedTaskId) ? parsedTaskId : undefined,
      });
      toast.success(`已一键清空 ${resp.updated} 条自动拦截 /24 网段`);
      await load(true);
      onChanged?.();
    } catch (e) {
      const msg = e instanceof Error ? e.message : "清理失败";
      setErr(msg);
      toast.error(msg);
    } finally {
      setBatchBusy(false);
    }
  };

  const toggleReason = (id: number) => {
    setExpandedReason((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  if (hideWhenEmpty && !loading && rows.length === 0 && !err) {
    return null;
  }

  return (
    <Card className={className}>
      <CardHeader className="gap-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <ShieldAlertIcon className="size-4 text-amber-500" />
              待授权范围
            </CardTitle>
            {summary.planner > 0 && (
              <Badge className="bg-amber-500/15 text-amber-600 hover:bg-amber-500/20">
                Planner 申请 {summary.planner}
              </Badge>
            )}
            {summary.auto_noise > 0 && (
              <Badge variant="secondary" className="text-xs font-normal">
                自动 /24 拦截 {summary.auto_noise}
              </Badge>
            )}
          </div>
          <div className="flex items-center gap-1.5">
            {summary.auto_noise > 0 && (
              <Button
                size="sm"
                variant="outline"
                className="h-7 text-xs text-muted-foreground"
                disabled={batchBusy}
                onClick={() => void dismissAllNoise()}
              >
                <Trash2Icon className="size-3.5" />
                一键驳回自动 /24（{summary.auto_noise}）
              </Button>
            )}
            <Button
              size="sm"
              variant="ghost"
              className="h-7 px-2"
              disabled={refreshing}
              onClick={() => void load(true)}
            >
              <RefreshCwIcon className={cn("size-3.5", refreshing && "animate-spin")} />
            </Button>
          </div>
        </div>
        <CardDescription className="text-xs">
          Planner 主动申请的常规域名/单 IP 在开启护栏自动授权时会直接放行；超出配额、命中公共云黑名单或网段（CIDR）的申请会落在这里等待拍板。批准后将立即写入测试范围并唤醒 Planner 继续推进。
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {err && <p className="text-xs text-red-500">{err}</p>}

        {/* Planner 主动申请主列表 */}
        {plannerRows.length > 0 ? (
          <div className="flex flex-col gap-2">
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-md bg-muted/40 px-2.5 py-1.5">
              <label className="flex cursor-pointer items-center gap-2 text-xs font-medium">
                <Checkbox checked={allPlannerSelected} onCheckedChange={toggleSelectAllPlanner} />
                <span>
                  Planner 主动申请（{plannerRows.length}）
                  {selectedPlannerIds.length > 0 ? ` · 已选 ${selectedPlannerIds.length} 条` : ""}
                </span>
              </label>
              <div className="flex items-center gap-1.5">
                <Button
                  size="sm"
                  variant="outline"
                  className="h-7 text-xs text-emerald-600"
                  disabled={batchBusy || selectedPlannerIds.length === 0}
                  onClick={() => void decideBatch(selectedPlannerIds, "approve")}
                >
                  <CheckIcon className="size-3.5" />
                  批量批准
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-7 text-xs text-red-500"
                  disabled={batchBusy || selectedPlannerIds.length === 0}
                  onClick={() => void decideBatch(selectedPlannerIds, "dismiss")}
                >
                  <XIcon className="size-3.5" />
                  批量驳回
                </Button>
              </div>
            </div>

            <div className="flex flex-col gap-2">
              {plannerRows.map((row) => {
                const reasonText = (row.reason ?? "").trim();
                const isLong = reasonText.length > 160;
                const expanded = expandedReason.has(row.id);
                return (
                  <div
                    key={row.id}
                    className="flex flex-col gap-1.5 rounded-md border border-amber-500/25 bg-amber-500/[0.03] px-3 py-2 text-sm"
                  >
                    <div className="flex flex-wrap items-center gap-2">
                      <Checkbox
                        checked={selected.has(row.id)}
                        onCheckedChange={() => toggleSelect(row.id)}
                        aria-label={`选择 ${row.value}`}
                      />
                      <Badge variant="outline" className="h-5 px-1.5 text-[11px] font-normal">
                        {PENDING_KIND_LABELS[row.kind] ?? row.kind}
                      </Badge>
                      <Badge
                        variant="secondary"
                        className="h-5 gap-1 bg-amber-500/15 px-1.5 text-[11px] font-normal text-amber-700 dark:text-amber-400"
                      >
                        <SparklesIcon className="size-3" />
                        {PENDING_SOURCE_LABELS[row.source ?? "planner"] ?? "Planner 申请"}
                      </Badge>
                      <span className="min-w-0 flex-1 break-all font-mono text-xs font-medium">{row.value}</span>
                      {!taskId && (
                        <Link
                          href={`/function/tasks/detail?id=${row.task_id}`}
                          className="max-w-56 truncate text-xs text-primary underline-offset-4 hover:underline"
                          title={row.task_name || `任务 #${row.task_id}`}
                        >
                          #{row.task_id} {row.task_name || ""}
                        </Link>
                      )}
                      {row.hits > 1 && (
                        <span className="shrink-0 text-xs text-muted-foreground" title="重复请求/发现次数">
                          ×{row.hits}
                        </span>
                      )}
                      <span className="shrink-0 text-[11px] text-muted-foreground">{fmtShortTime(row.last_seen)}</span>
                      <div className="flex shrink-0 items-center gap-1">
                        <Button
                          size="sm"
                          variant="outline"
                          className="h-6 px-2 text-xs text-emerald-600"
                          disabled={busyId === row.id || batchBusy}
                          onClick={() => void decideOne(row, "approve")}
                        >
                          批准
                        </Button>
                        <Button
                          size="sm"
                          variant="ghost"
                          className="h-6 px-2 text-xs text-red-500"
                          disabled={busyId === row.id || batchBusy}
                          onClick={() => void decideOne(row, "dismiss")}
                        >
                          驳回
                        </Button>
                      </div>
                    </div>
                    {reasonText ? (
                      <div className="pl-6 text-xs leading-relaxed text-muted-foreground">
                        <span className="font-medium text-foreground/80">申请依据：</span>
                        <span>{isLong && !expanded ? `${reasonText.slice(0, 160)}…` : reasonText}</span>
                        {isLong && (
                          <button
                            type="button"
                            className="ml-1.5 text-primary underline-offset-2 hover:underline"
                            onClick={() => toggleReason(row.id)}
                          >
                            {expanded ? "收起" : "展开全文"}
                          </button>
                        )}
                      </div>
                    ) : (
                      <div className="pl-6 text-xs text-muted-foreground">（未填写申请依据）</div>
                    )}
                  </div>
                );
              })}
            </div>
          </div>
        ) : (
          !loading && (
            <p className="text-xs text-muted-foreground">
              暂无 Planner 主动提交的待授权范围申请。
            </p>
          )
        )}

        {/* 自动拦截 /24 噪音折叠分组 */}
        {noiseRows.length > 0 && (
          <Collapsible open={noiseOpen} onOpenChange={setNoiseOpen} className="rounded-md border bg-muted/20">
            <div className="flex items-center justify-between gap-2 px-3 py-2">
              <CollapsibleTrigger asChild>
                <button
                  type="button"
                  className="flex flex-1 items-center gap-1.5 text-left text-xs font-medium text-muted-foreground hover:text-foreground"
                >
                  {noiseOpen ? <ChevronDownIcon className="size-3.5" /> : <ChevronRightIcon className="size-3.5" />}
                  <span>
                    自动拦截的 /24 网段（{noiseRows.length} 条 · 不计入红点，通常为 CDN/共享宿主噪音）
                  </span>
                </button>
              </CollapsibleTrigger>
              <Button
                size="sm"
                variant="ghost"
                className="h-6 px-2 text-xs text-red-500"
                disabled={batchBusy}
                onClick={() => void dismissAllNoise()}
              >
                全部驳回
              </Button>
            </div>
            <CollapsibleContent className="border-t px-3 py-2">
              <div className="flex max-h-72 flex-col gap-1.5 overflow-y-auto">
                {noiseRows.map((row) => (
                  <div
                    key={row.id}
                    className="flex flex-wrap items-center gap-2 rounded border bg-background px-2.5 py-1.5 text-xs"
                  >
                    <Badge variant="outline" className="h-5 px-1.5 text-[11px] font-normal">
                      {PENDING_KIND_LABELS[row.kind] ?? row.kind}
                    </Badge>
                    <span className="min-w-0 flex-1 truncate font-mono">{row.value}</span>
                    {!taskId && (
                      <Link
                        href={`/function/tasks/detail?id=${row.task_id}`}
                        className="max-w-44 truncate text-primary underline-offset-4 hover:underline"
                      >
                        #{row.task_id} {row.task_name || ""}
                      </Link>
                    )}
                    <span className="text-muted-foreground">{row.reason || PENDING_SOURCE_LABELS[row.source ?? ""]}</span>
                    {row.hits > 1 && <span className="text-muted-foreground">×{row.hits}</span>}
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 px-1.5 text-xs text-emerald-600"
                      disabled={busyId === row.id || batchBusy}
                      onClick={() => void decideOne(row, "approve")}
                    >
                      批准
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 px-1.5 text-xs text-red-500"
                      disabled={busyId === row.id || batchBusy}
                      onClick={() => void decideOne(row, "dismiss")}
                    >
                      驳回
                    </Button>
                  </div>
                ))}
              </div>
            </CollapsibleContent>
          </Collapsible>
        )}
      </CardContent>
    </Card>
  );
}
