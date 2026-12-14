"use client";

// 空间清理页。
//
// 判定真源全在 Go（server/workspace_retention.go 的 scanWorkspaceDir）：这一页
// 只负责把「谁占了盘、能回收多少、删了什么」摆出来。不做任何本地估算 ——
// 页面上显示的可回收字节和点下去真删掉的东西必须是同一份清单。

import * as React from "react";
import { toast } from "sonner";
import {
  ArchiveIcon,
  BoxesIcon,
  FileWarningIcon,
  HardDriveIcon,
  Loader2Icon,
  PackageIcon,
  RefreshCwIcon,
  Trash2Icon,
  WrenchIcon,
} from "lucide-react";

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Separator } from "@/components/ui/separator";
import { Switch } from "@/components/ui/switch";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { api } from "@/lib/api";
import type {
  IntentRecord,
  StorageOverview,
  StorageQuickCleanReport,
  StorageReclaimReport,
  StorageTaskRow,
} from "@/lib/api";

const CATEGORY_ICONS: Record<string, React.ComponentType<{ className?: string }>> = {
  source: PackageIcon,
  cache: BoxesIcon,
  scratch: WrenchIcon,
  archive: ArchiveIcon,
  coredump: FileWarningIcon,
};

function fmtBytes(n: number): string {
  if (!n) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i += 1;
  }
  return `${v >= 100 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

function fmtTime(iso?: string): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  return d.toLocaleString();
}

const STATUS_LABELS: Record<string, string> = {
  pending: "待开始",
  running: "运行中",
  done: "已完成",
  failed: "失败",
  stopped: "已停止",
};

export default function StoragePage() {
  const [ov, setOv] = React.useState<StorageOverview | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [selected, setSelected] = React.useState<Set<string>>(new Set());
  const [categories, setCategories] = React.useState<Set<string>>(new Set());
  const [confirmOpen, setConfirmOpen] = React.useState(false);
  const [ignoreIdle, setIgnoreIdle] = React.useState(false);
  // 自动清理与意图收敛的可调参数。初值从 overview 带回来，保存后以后端返回值为准。
  const [cacheHours, setCacheHours] = React.useState<string>("6");
  const [minFreeMB, setMinFreeMB] = React.useState<string>("5000");
  const [cleanupDelay, setCleanupDelay] = React.useState<string>("1800");
  const [workerTxDays, setWorkerTxDays] = React.useState<string>("0");
  const [savingSettings, setSavingSettings] = React.useState(false);
  // 手动快速清理：不选任务、不等倒计时，直接清已结束意图里的派生目录。
  const [quickOpen, setQuickOpen] = React.useState(false);
  const [quickBusy, setQuickBusy] = React.useState(false);
  const [quickReport, setQuickReport] = React.useState<StorageQuickCleanReport | null>(null);
  // 意图收敛：记录完整片删的模式开关 + 记录列表 + 记录查看。
  const [cleanupDelete, setCleanupDelete] = React.useState(false);
  const [records, setRecords] = React.useState<IntentRecord[]>([]);
  const [recordsLoading, setRecordsLoading] = React.useState(false);
  const [recordView, setRecordView] = React.useState<Record<string, unknown> | null>(null);
  const [busy, setBusy] = React.useState(false);
  const [report, setReport] = React.useState<StorageReclaimReport | null>(null);

  const load = React.useCallback(
    async (refresh: boolean) => {
      try {
        const next = await api.storageOverview(refresh);
        setOv(next);
      } catch (e) {
        toast.error(e instanceof Error ? e.message : "扫描失败");
      } finally {
        setLoading(false);
      }
    },
    [],
  );

  React.useEffect(() => {
    void load(false);
  }, [load]);

  // 扫描是后台跑的：还在扫的时候隔两秒问一次，扫完停下。
  React.useEffect(() => {
    if (!ov?.scanning) return;
    const t = window.setTimeout(() => void load(false), 2000);
    return () => window.clearTimeout(t);
  }, [ov?.scanning, load]);

  // 只播种一次：轮询刷新不能把用户正在编辑的输入框覆盖掉。
  const seeded = React.useRef(false);
  React.useEffect(() => {
    if (!ov || seeded.current) return;
    // 扫描的第一段还没落地时，overview 里全是零值。拿它播种会让输入框显示
    // 「0 小时 / 0 MB」，看起来像参数被清空了。等 cleanup_mode 或 scanned_at
    // 有值再播种。
    if (!ov.cleanup_mode && !ov.scanned_at) return;
    seeded.current = true;
    setCacheHours(String(ov.cache_hours ?? 6));
    setMinFreeMB(String(ov.min_free_mb ?? 5000));
    setCleanupDelay(String(ov.cleanup_delay_seconds ?? 1800));
    setWorkerTxDays(String(ov.worker_transcript_retention_days ?? 0));
    setCleanupDelete(ov.cleanup_mode === "delete");
  }, [ov]);

  const loadRecords = React.useCallback(async () => {
    setRecordsLoading(true);
    try {
      setRecords(await api.storageRecords(undefined, 100));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "读取记录失败");
    } finally {
      setRecordsLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void loadRecords();
  }, [loadRecords]);

  const runConverge = async () => {
    try {
      await api.storageConverge();
      toast.success("已触发一轮收敛，稍后刷新记录");
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "触发失败");
    }
  };

  const viewRecord = async (id: number) => {
    try {
      setRecordView(await api.storageRecordContent(id));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "读取记录失败");
    }
  };

  const saveSettings = async () => {
    const h = Number(cacheHours);
    const mb = Number(minFreeMB);
    const delay = Number(cleanupDelay);
    const txDays = Number(workerTxDays);
    if (
      !Number.isFinite(h) ||
      !Number.isFinite(mb) ||
      !Number.isFinite(delay) ||
      !Number.isFinite(txDays) ||
      h < 0 ||
      mb < 0 ||
      delay < 0 ||
      txDays < 0
    ) {
      toast.error("参数都必须是非负数字");
      return;
    }
    setSavingSettings(true);
    try {
      const res = await api.storageSaveSettings({
        cache_hours: Math.round(h * 100) / 100,
        min_free_mb: Math.round(mb),
        cleanup_mode: cleanupDelete ? "delete" : "record",
        cleanup_delay_seconds: Math.round(delay),
        worker_transcript_retention_days: Math.round(txDays),
      });
      setCacheHours(String(res.cache_hours));
      setMinFreeMB(String(res.min_free_mb));
      setCleanupDelay(String(res.cleanup_delay_seconds));
      setWorkerTxDays(String(res.worker_transcript_retention_days ?? 0));
      setCleanupDelete(res.cleanup_mode === "delete");
      toast.success("已保存，自动清理下一轮生效");
      void load(true);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "保存失败");
    } finally {
      setSavingSettings(false);
    }
  };

  const rows = React.useMemo<StorageTaskRow[]>(() => ov?.tasks ?? [], [ov]);
  const labels = ov?.labels ?? {};

  const selectedRows = React.useMemo(
    () => rows.filter((r) => selected.has(r.task_id)),
    [rows, selected],
  );
  const selectedBytes = selectedRows.reduce((sum, r) => sum + r.reclaim_bytes, 0);

  const toggle = (id: string) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const toggleAllIdle = () => {
    // 「在跑」不再是排除条件：一个跑了三天的任务，绝大多数意图早就结束了。
    const idle = rows.filter((r) => r.reclaim_bytes > 0);
    if (idle.length > 0 && idle.every((r) => selected.has(r.task_id))) {
      setSelected(new Set());
    } else {
      setSelected(new Set(idle.map((r) => r.task_id)));
    }
  };

  const runQuickClean = async (dryRun: boolean) => {
    setQuickBusy(true);
    try {
      const res = await api.storageQuickClean({ dry_run: dryRun, idle_minutes: 10 });
      setQuickReport(res);
      if (dryRun) {
        toast.success(`预览：可释放 ${fmtBytes(res.freed)}（${res.dirs} 个目录，未删除）`);
      } else {
        toast.success(`已释放 ${fmtBytes(res.freed)}，跳过了 ${res.busy} 个刚写入的目录`);
        setQuickOpen(false);
        void load(true);
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "清理失败");
    } finally {
      setQuickBusy(false);
    }
  };

  const runReclaim = async (dryRun: boolean) => {
    if (selectedRows.length === 0) return;
    setBusy(true);
    try {
      const body = {
        task_ids: selectedRows.map((r) => r.task_id),
        categories: Array.from(categories),
        ignore_idle: ignoreIdle,
        dry_run: dryRun,
      };
      const res = await api.storageReclaim(body);
      setReport(res);
      if (dryRun) {
        toast.success(`预览：可释放 ${fmtBytes(res.freed)}（未删除任何文件）`);
      } else {
        toast.success(`已释放 ${fmtBytes(res.freed)}`);
        setSelected(new Set());
        void load(true);
      }
    } catch (e) {
      toast.error(e instanceof Error ? e.message : "清理失败");
    } finally {
      setBusy(false);
      setConfirmOpen(false);
    }
  };

  const diskPercent =
    ov && ov.disk_bytes > 0
      ? Math.min(100, Math.round(((ov.disk_bytes - ov.free_bytes) / ov.disk_bytes) * 100))
      : 0;
  const lowDisk = ov && ov.free_bytes > 0 && ov.free_bytes < 3 * 1024 * 1024 * 1024;

  return (
    <div className="flex h-full flex-col gap-4 overflow-y-auto p-4">
      <div className="flex items-start justify-between gap-4">
        <div>
          <h1 className="flex items-center gap-2 text-lg font-semibold">
            <HardDriveIcon className="size-5" />
            空间清理
          </h1>
          <p className="mt-1 text-sm text-muted-foreground">
            清理范围是「已结束意图」的目录：源码副本、构建缓存、解包目录、下载的压缩包、core dump。
            正在跑的任务也能清 —— 它已经结束的那些意图不会再被写。任务根目录、运行中意图、
            产出目录（artifacts / releases、cmd-output、screenshots）与数据库记录一律不动。
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button
            size="sm"
            variant="destructive"
            disabled={loading || busy || quickBusy || ov?.scanning}
            onClick={() => setQuickOpen(true)}
          >
            <Trash2Icon className="mr-1 size-4" />
            快速清理
          </Button>
          <Button
            variant="outline"
            size="sm"
            disabled={loading || busy || ov?.scanning}
            onClick={() => void load(true)}
          >
            {ov?.scanning ? (
              <Loader2Icon className="mr-1 size-4 animate-spin" />
            ) : (
              <RefreshCwIcon className="mr-1 size-4" />
            )}
            {ov?.scanning ? "扫描中" : "重新扫描"}
          </Button>
        </div>
      </div>

      {/* 磁盘概况 */}
      <Card>
        <CardContent className="flex flex-col gap-3 pt-6">
          <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
            <span className="font-medium">
              {ov && ov.disk_bytes > 0 ? (
                <>
                  磁盘已用 {diskPercent}%
                  <span className="ml-2 font-normal text-muted-foreground">
                    {fmtBytes(ov.disk_bytes - ov.free_bytes)} / {fmtBytes(ov.disk_bytes)}
                    ，可用 {fmtBytes(ov.free_bytes)}
                  </span>
                </>
              ) : (
                <span className="font-normal text-muted-foreground">磁盘信息读取中…</span>
              )}
            </span>
            <span className="text-muted-foreground">
              任务工作区 {fmtBytes(ov?.tasks_bytes ?? 0)}，其中可回收{" "}
              <span className="font-medium text-foreground">
                {fmtBytes(rows.reduce((s, r) => s + r.reclaim_bytes, 0))}
              </span>
            </span>
          </div>
          <div className="h-2 w-full overflow-hidden rounded-full bg-muted">
            <div
              className={lowDisk ? "h-full bg-destructive" : "h-full bg-primary"}
              style={{ width: `${diskPercent}%` }}
            />
          </div>
          <div className="text-xs text-muted-foreground">
            自动清理每 5 分钟跑一次，按下面的参数在后台回收已结束意图与非规范子目录的缓存。
            {ov?.scanned_at && new Date(ov.scanned_at).getFullYear() > 1
              ? ` 上次扫描 ${fmtTime(ov.scanned_at)}。`
              : " 尚未完成首次扫描。"}
            {ov?.error ? ` 扫描告警：${ov.error}` : ""}
          </div>
          <Separator />
          <div className="flex flex-wrap items-end gap-4">
            <div className="flex flex-col gap-1.5">
              <label className="text-xs font-medium text-muted-foreground">
                兜底缓存窗口（小时）
              </label>
              <div className="flex items-center gap-2">
                <Input
                  className="h-8 w-24"
                  inputMode="decimal"
                  value={cacheHours}
                  onChange={(e) => setCacheHours(e.target.value)}
                />
                <span className="text-xs text-muted-foreground">
                  支持小数（如 0.5）；0 = 关闭
                </span>
              </div>
            </div>
            <div className="flex flex-col gap-1.5">
              <label className="text-xs font-medium text-muted-foreground">
                紧急模式阈值（MB）
              </label>
              <div className="flex items-center gap-2">
                <Input
                  className="h-8 w-24"
                  inputMode="numeric"
                  value={minFreeMB}
                  onChange={(e) => setMinFreeMB(e.target.value)}
                />
                <span className="text-xs text-muted-foreground">
                  低于此值窗口缩到 10 分钟；0 = 关闭
                </span>
              </div>
            </div>
            <div className="flex flex-col gap-1.5">
              <label className="text-xs font-medium text-muted-foreground">
                收敛延迟（秒）
              </label>
              <div className="flex items-center gap-2">
                <Input
                  className="h-8 w-24"
                  inputMode="numeric"
                  value={cleanupDelay}
                  onChange={(e) => setCleanupDelay(e.target.value)}
                />
                <span className="text-xs text-muted-foreground">
                  意图结束后等多久留记录并清理
                </span>
              </div>
            </div>
            <div className="flex flex-col gap-1.5">
              <label className="text-xs font-medium text-muted-foreground">
                Worker 原始明细保留（天）
              </label>
              <div className="flex items-center gap-2">
                <Input
                  className="h-8 w-24"
                  inputMode="numeric"
                  value={workerTxDays}
                  onChange={(e) => setWorkerTxDays(e.target.value)}
                />
                <span className="text-xs text-muted-foreground">
                  0 = 永久保留（不影响主对话与漏洞报告）
                </span>
              </div>
            </div>
            <label className="flex cursor-pointer items-center gap-2 pb-2 text-xs text-muted-foreground">
              <Switch checked={cleanupDelete} onCheckedChange={setCleanupDelete} />
              意图结束后留记录并整片删工作区（当前{cleanupDelete ? "：删除" : "：只记录"}）
            </label>
            <Button size="sm" variant="outline" disabled={savingSettings} onClick={() => void saveSettings()}>
              {savingSettings ? <Loader2Icon className="mr-1 size-4 animate-spin" /> : null}
              保存
            </Button>
            <span className="pb-2 text-xs text-muted-foreground">
              当前生效：{ov?.window_hours ?? 0} 小时窗口 / 源码副本与 work/{" "}
              {ov?.repo_window_hours ?? 0} 小时
            </span>
          </div>
        </CardContent>
      </Card>

      {/* 类别筛选 */}
      <div className="flex flex-wrap items-center gap-3">
        <span className="text-sm text-muted-foreground">只清理：</span>
        {(ov?.categories ?? []).map((c) => {
          const Icon = CATEGORY_ICONS[c] ?? PackageIcon;
          const on = categories.has(c);
          return (
            <button
              key={c}
              type="button"
              onClick={() => {
                setCategories((prev) => {
                  const next = new Set(prev);
                  if (next.has(c)) next.delete(c);
                  else next.add(c);
                  return next;
                });
              }}
              className={`flex items-center gap-1 rounded-md border px-2 py-1 text-xs transition-colors ${
                on ? "border-primary bg-primary/10 text-primary" : "text-muted-foreground hover:bg-muted"
              }`}
            >
              <Icon className="size-3.5" />
              {labels[c] ?? c}
            </button>
          );
        })}
        <span className="text-xs text-muted-foreground">
          {categories.size === 0 ? "（不选 = 全部类别）" : ""}
        </span>
      </div>

      {/* 任务表 */}
      <Card className="flex-1">
        <CardHeader className="flex flex-row items-center justify-between gap-2 pb-3">
          <CardTitle className="text-sm">
            任务工作区（{rows.length} 个，按占用降序）
          </CardTitle>
          <div className="flex flex-wrap items-center gap-2">
            <label className="mr-1 flex cursor-pointer items-center gap-2 text-xs text-muted-foreground">
              <Switch checked={ignoreIdle} onCheckedChange={setIgnoreIdle} />
              忽略静默期
            </label>
            <Button variant="outline" size="sm" onClick={toggleAllIdle}>
              全选有可回收内容的任务
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={busy || selectedRows.length === 0}
              onClick={() => void runReclaim(true)}
            >
              预览
            </Button>
            <Button
              size="sm"
              disabled={busy || selectedRows.length === 0}
              onClick={() => setConfirmOpen(true)}
            >
              <Trash2Icon className="mr-1 size-4" />
              清理所选（{fmtBytes(selectedBytes)}）
            </Button>
          </div>
        </CardHeader>
        <CardContent className="p-0">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="w-10" />
                <TableHead className="w-16">任务</TableHead>
                <TableHead>名称</TableHead>
                <TableHead className="w-24">状态</TableHead>
                <TableHead className="w-28 text-right">占用</TableHead>
                <TableHead className="w-28 text-right">可回收</TableHead>
                <TableHead>分类</TableHead>
                <TableHead className="w-40">最后写入</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {loading && rows.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={8} className="py-10 text-center text-sm text-muted-foreground">
                    <Loader2Icon className="mr-2 inline size-4 animate-spin" />
                    正在扫描工作区…
                  </TableCell>
                </TableRow>
              ) : rows.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={8} className="py-10 text-center text-sm text-muted-foreground">
                    没有任务工作区
                  </TableCell>
                </TableRow>
              ) : (
                rows.map((r) => {
                  const disabled = r.reclaim_bytes <= 0;
                  return (
                    <TableRow key={r.task_id} className={disabled ? "opacity-60" : undefined}>
                      <TableCell>
                        <Checkbox
                          checked={selected.has(r.task_id)}
                          disabled={disabled}
                          onCheckedChange={() => toggle(r.task_id)}
                        />
                      </TableCell>
                      <TableCell className="font-mono text-xs">#{r.task_id}</TableCell>
                      <TableCell className="max-w-[22rem] truncate" title={r.name}>
                        {r.name || "—"}
                      </TableCell>
                      <TableCell>
                        <div className="flex flex-col gap-1">
                          <Badge variant={r.running ? "default" : "secondary"}>
                            {r.running ? "运行中" : (STATUS_LABELS[r.status] ?? (r.status || "—"))}
                          </Badge>
                          <span className="text-[11px] text-muted-foreground">
                            {r.done_intents} 已结束
                            {r.active_intents > 0 ? ` / ${r.active_intents} 在跑` : ""}
                          </span>
                        </div>
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs">
                        {fmtBytes(r.total_bytes)}
                      </TableCell>
                      <TableCell className="text-right font-mono text-xs">
                        {r.reclaim_bytes > 0 ? (
                          <span className="text-primary">{fmtBytes(r.reclaim_bytes)}</span>
                        ) : (
                          <span className="text-muted-foreground">—</span>
                        )}
                      </TableCell>
                      <TableCell>
                        <div className="flex flex-wrap gap-1">
                          {(ov?.categories ?? [])
                            .filter((c) => (r.reclaimable?.[c] ?? 0) > 0)
                            .map((c) => {
                              const Icon = CATEGORY_ICONS[c] ?? PackageIcon;
                              return (
                                <span
                                  key={c}
                                  className="flex items-center gap-1 rounded border px-1.5 py-0.5 text-[11px] text-muted-foreground"
                                  title={`${labels[c] ?? c}：${fmtBytes(r.reclaimable[c])}`}
                                >
                                  <Icon className="size-3" />
                                  {labels[c] ?? c} {fmtBytes(r.reclaimable[c])}
                                </span>
                              );
                            })}
                        </div>
                      </TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {fmtTime(r.last_write)}
                      </TableCell>
                    </TableRow>
                  );
                })
              )}
            </TableBody>
          </Table>
        </CardContent>
      </Card>

      {/* 意图记录 */}
      <Card>
        <CardHeader className="flex flex-row items-center justify-between gap-2 pb-3">
          <CardTitle className="text-sm">
            意图记录（{records.length} 条）· 结束后先记录，再决定删不删
          </CardTitle>
          <div className="flex items-center gap-2">
            <Button size="sm" variant="outline" onClick={() => void runConverge()}>
              立即收敛一轮
            </Button>
            <Button size="sm" variant="ghost" disabled={recordsLoading} onClick={() => void loadRecords()}>
              {recordsLoading ? <Loader2Icon className="mr-1 size-4 animate-spin" /> : null}
              刷新
            </Button>
          </div>
        </CardHeader>
        <CardContent className="p-0">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="w-16">任务</TableHead>
                <TableHead className="w-20">意图</TableHead>
                <TableHead className="w-24">状态</TableHead>
                <TableHead>摘要</TableHead>
                <TableHead className="w-20 text-right">文件</TableHead>
                <TableHead className="w-28 text-right">释放</TableHead>
                <TableHead className="w-20">已删</TableHead>
                <TableHead className="w-40">时间</TableHead>
                <TableHead className="w-16" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {records.length === 0 ? (
                <TableRow>
                  <TableCell colSpan={9} className="py-8 text-center text-sm text-muted-foreground">
                    还没有记录 —— 意图结束后会在下一轮收敛时生成
                  </TableCell>
                </TableRow>
              ) : (
                records.map((r) => (
                  <TableRow key={r.ID}>
                    <TableCell className="font-mono text-xs">#{r.TaskID}</TableCell>
                    <TableCell className="font-mono text-xs">
                      {r.Kind === "task_root" ? "任务工作区" : `i${r.IntentID}`}
                    </TableCell>
                    <TableCell>
                      <Badge variant="secondary">{STATUS_LABELS[r.State] ?? r.State}</Badge>
                    </TableCell>
                    <TableCell className="max-w-[26rem] truncate" title={r.Summary}>
                      {r.Summary || "—"}
                    </TableCell>
                    <TableCell className="text-right font-mono text-xs">{r.FileCount}</TableCell>
                    <TableCell className="text-right font-mono text-xs">
                      {r.FreedBytes > 0 ? fmtBytes(r.FreedBytes) : "—"}
                    </TableCell>
                    <TableCell>
                      {r.Deleted ? (
                        <Badge>已删</Badge>
                      ) : (
                        <span className="text-xs text-muted-foreground">保留</span>
                      )}
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground">
                      {fmtTime(r.CreatedAt)}
                    </TableCell>
                    <TableCell>
                      <Button size="sm" variant="ghost" onClick={() => void viewRecord(r.ID)}>
                        查看
                      </Button>
                    </TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </CardContent>
      </Card>

      {/* 报告 */}
      {report ? (
        <Card>
          <CardHeader className="pb-3">
            <CardTitle className="text-sm">
              {report.dry_run ? "预览报告" : "清理报告"} · 合计释放 {fmtBytes(report.freed)} ·{" "}
              {report.items} 项
            </CardTitle>
          </CardHeader>
          <CardContent className="flex flex-col gap-3">
            {report.tasks.length === 0 ? (
              <p className="text-sm text-muted-foreground">没有需要处理的任务。</p>
            ) : (
              report.tasks.map((t) => (
                <div key={t.task_id} className="rounded-md border p-3 text-sm">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="font-medium">任务 #{t.task_id}</span>
                    <span className="font-mono text-xs">
                      {fmtBytes(t.freed)} · {t.items} 项
                    </span>
                  </div>
                  {t.skipped ? (
                    <p className="mt-1 text-xs text-muted-foreground">跳过：{t.skipped}</p>
                  ) : null}
                  {Object.keys(t.by_category ?? {}).length > 0 ? (
                    <div className="mt-2 flex flex-wrap gap-2">
                      {Object.entries(t.by_category).map(([c, b]) => (
                        <span key={c} className="rounded bg-muted px-1.5 py-0.5 text-xs">
                          {labels[c] ?? c} {fmtBytes(b)}
                        </span>
                      ))}
                    </div>
                  ) : null}
                  {t.paths && t.paths.length > 0 ? (
                    <>
                      <Separator className="my-2" />
                      <details>
                        <summary className="cursor-pointer text-xs text-muted-foreground">
                          删除路径（前 {t.paths.length} 条）
                        </summary>
                        <ul className="mt-1 space-y-0.5">
                          {t.paths.map((p) => (
                            <li key={p} className="break-all font-mono text-[11px] text-muted-foreground">
                              {p}
                            </li>
                          ))}
                        </ul>
                      </details>
                    </>
                  ) : null}
                </div>
              ))
            )}
          </CardContent>
        </Card>
      ) : null}

      <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>确认清理 {selectedRows.length} 个任务的工作区？</AlertDialogTitle>
            <AlertDialogDescription>
              预计释放 <span className="font-medium text-foreground">{fmtBytes(selectedBytes)}</span>
              。这一步不可撤销：已结束意图下的源码副本、构建缓存、解包目录、下载的压缩包会被真实删除。
              任务根目录、正在运行的意图、产出目录（artifacts / releases、cmd-output、screenshots）
              和数据库里的任务、漏洞、会话记录都不会动。
              {categories.size > 0 ? ` 本次只清理：${Array.from(categories).map((c) => labels[c] ?? c).join("、")}。` : ""}
              {ignoreIdle ? " 已开启忽略静默期：刚写完不久的缓存也会被清掉。" : ""}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={busy}>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={busy}
              onClick={(e) => {
                e.preventDefault();
                void runReclaim(false);
              }}
            >
              {busy ? <Loader2Icon className="mr-1 size-4 animate-spin" /> : null}
              确认清理
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={quickOpen} onOpenChange={setQuickOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>快速清理已结束意图的派生目录？</AlertDialogTitle>
            <AlertDialogDescription>
              不按任务挑、不等倒计时：把所有<span className="font-medium text-foreground">已结束意图</span>
              里的源码副本、解包目录、构建产物、临时目录删掉。保留 cmd-output、screenshots、
              artifacts、releases，正在运行的意图一个字节不碰；10 分钟内有写入的目录自动跳过。
            </AlertDialogDescription>
          </AlertDialogHeader>
          {quickReport ? (
            <div className="rounded-md border p-3 text-sm">
              <div className="font-medium">
                {quickReport.dry_run ? "预览" : "已执行"}：{quickReport.dirs} 个目录，{" "}
                {fmtBytes(quickReport.freed)}，跳过 {quickReport.busy} 个忙碌目录
              </div>
              {quickReport.paths && quickReport.paths.length > 0 ? (
                <details className="mt-2">
                  <summary className="cursor-pointer text-xs text-muted-foreground">
                    目录（前 {quickReport.paths.length} 条）
                  </summary>
                  <ul className="mt-1 max-h-48 space-y-0.5 overflow-y-auto">
                    {quickReport.paths.map((p) => (
                      <li key={p} className="break-all font-mono text-[11px] text-muted-foreground">
                        {p}
                      </li>
                    ))}
                  </ul>
                </details>
              ) : null}
            </div>
          ) : null}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={quickBusy}>取消</AlertDialogCancel>
            <Button variant="outline" size="sm" disabled={quickBusy} onClick={() => void runQuickClean(true)}>
              先预览
            </Button>
            <AlertDialogAction
              disabled={quickBusy}
              onClick={(e) => {
                e.preventDefault();
                void runQuickClean(false);
              }}
            >
              {quickBusy ? <Loader2Icon className="mr-1 size-4 animate-spin" /> : null}
              确认清理
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog
        open={!!recordView}
        onOpenChange={(open) => {
          if (!open) setRecordView(null);
        }}
      >
        <AlertDialogContent className="max-w-3xl">
          <AlertDialogHeader>
            <AlertDialogTitle>意图记录内容</AlertDialogTitle>
            <AlertDialogDescription>
              收敛时落盘的 JSON：结论 + 该意图的 fact 引用 + 文件清单 + 可复用脚本。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <pre className="max-h-[60vh] overflow-auto rounded-md border bg-muted p-3 text-[11px] leading-relaxed">
            {recordView ? JSON.stringify(recordView, null, 2) : ""}
          </pre>
          <AlertDialogFooter>
            <AlertDialogAction onClick={() => setRecordView(null)}>关闭</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
