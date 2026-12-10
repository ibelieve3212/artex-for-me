"use client";

// WebShell 管理页：人工登记 HTTP 马 → 终端/文件操作 → 可选「用 AI 对话操作」。
//
// 执行与文件操作复用既有 /api/sessions/{id}/* 接口（同一条立足点会话链路），
// 本页只负责管理面（建/改/删/测）与工作台布局。

import * as React from "react";

import {
  BotIcon,
  ChevronRightIcon,
  Loader2Icon,
  NetworkIcon,
  PencilIcon,
  PlugZapIcon,
  PlusIcon,
  RefreshCwIcon,
  SearchIcon,
  SquareTerminalIcon,
  Trash2Icon,
} from "lucide-react";
import Link from "next/link";
import { toast } from "sonner";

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
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { ScrollArea } from "@/components/ui/scroll-area";
import { api } from "@/lib/api";
import type { WebShellRow } from "@/lib/types";
import { cn } from "@/lib/utils";

import { WebShellConsole } from "./_components/webshell-console";
import { WebShellForm } from "./_components/webshell-form";

function fmtWhen(s?: string) {
  if (!s) return "";
  const d = new Date(s);
  if (Number.isNaN(d.getTime()) || d.getFullYear() < 2000) return "";
  return d.toLocaleString("zh-CN", { month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" });
}

function stateDot(status: string) {
  return (
    <span
      className={cn("size-2 shrink-0 rounded-full", status === "alive" ? "bg-emerald-500" : "bg-rose-500")}
      title={status === "alive" ? "存活" : "已失联"}
    />
  );
}

export default function WebShellPage() {
  const [rows, setRows] = React.useState<WebShellRow[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [selectedId, setSelectedId] = React.useState<string>("");
  const [formOpen, setFormOpen] = React.useState(false);
  const [editing, setEditing] = React.useState<WebShellRow | null>(null);
  const [confirming, setConfirming] = React.useState<WebShellRow | null>(null);
  const [busyId, setBusyId] = React.useState<string>("");
  const [query, setQuery] = React.useState("");
  const [statusFilter, setStatusFilter] = React.useState("all");
  const [bulkRunning, setBulkRunning] = React.useState(false);
  const [bulkDone, setBulkDone] = React.useState(0);
  const [assetBusy, setAssetBusy] = React.useState(false);
  const [handoffTarget, setHandoffTarget] = React.useState<WebShellRow | null>(null);
  const [handoffBusy, setHandoffBusy] = React.useState(false);
  const [collapsedGroups, setCollapsedGroups] = React.useState<Set<string>>(new Set());

  const load = React.useCallback(async () => {
    try {
      const items = await api.webshells();
      setRows(items);
      setSelectedId((cur) => (items.some((r) => String(r.id) === cur) ? cur : String(items[0]?.id ?? "")));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "读取 WebShell 列表失败");
    } finally {
      setLoading(false);
    }
  }, []);

  React.useEffect(() => {
    void load();
  }, [load]);

  const filtered = React.useMemo(() => {
    const q = query.trim().toLowerCase();
    return rows.filter((r) => {
      if (statusFilter !== "all" && r.status !== statusFilter) return false;
      if (!q) return true;
      return [r.name, r.url, r.remark, r.lang, r.task_goal].some((v) => (v ?? "").toLowerCase().includes(q));
    });
  }, [rows, query, statusFilter]);

  // 筛选后选中项可能被隐藏：自动落到当前可见的第一条。
  React.useEffect(() => {
    if (filtered.length === 0) {
      if (selectedId) setSelectedId("");
      return;
    }
    if (!filtered.some((r) => String(r.id) === selectedId)) setSelectedId(String(filtered[0].id));
  }, [filtered, selectedId]);

  // 台账按所属任务分组：组名取任务名称（取不到用 "任务 #id"），未关联的放最后。
  // 分组只影响展示，搜索/状态筛选仍作用在整行上。
  type RowGroup = { key: string; label: string; rows: WebShellRow[] };
  const groups = React.useMemo(() => {
    const map = new Map<string, RowGroup>();
    for (const r of filtered) {
      const key = r.created_by_task ? String(r.created_by_task) : "0";
      const label = r.created_by_task ? r.task_name || `任务 #${r.created_by_task}` : "未关联任务（全局）";
      if (!map.has(key)) map.set(key, { key, label, rows: [] });
      map.get(key)!.rows.push(r);
    }
    return [...map.values()].sort((a, b) => {
      if (a.key === "0") return 1;
      if (b.key === "0") return -1;
      return Number(b.key) - Number(a.key);
    });
  }, [filtered]);

  const toggleGroup = React.useCallback((key: string) => {
    setCollapsedGroups((cur) => {
      const next = new Set(cur);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }, []);

  const selected = rows.find((r) => String(r.id) === selectedId) ?? null;

  async function testConn(row: WebShellRow) {
    setBusyId(String(row.id));
    try {
      const r = await api.testWebshell(row.id);
      if (r.alive) toast.success(`#${row.id} 连接正常`);
      else toast.error(`#${row.id} 不通：${r.error ?? "无响应"}`);
      await load();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "测试失败");
    } finally {
      setBusyId("");
    }
  }

  async function probeAll() {
    if (bulkRunning || filtered.length === 0) return;
    setBulkRunning(true);
    setBulkDone(0);
    let alive = 0;
    let dead = 0;
    for (const row of filtered) {
      setBusyId(String(row.id));
      try {
        const r = await api.testWebshell(row.id);
        if (r.alive) alive++;
        else dead++;
      } catch {
        dead++;
      }
      setBulkDone((n) => n + 1);
    }
    setBusyId("");
    setBulkRunning(false);
    await load();
    toast.success(`探活完成：${alive} 存活 / ${dead} 失联`);
  }

  async function registerAsset(row: WebShellRow) {
    setAssetBusy(true);
    try {
      const r = await api.registerWebshellAsset(row.id);
      toast.success(r.existing ? `已关联资产 #${r.asset_id}` : `已登记为资产 #${r.asset_id}`);
      await load();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "登记资产失败");
    } finally {
      setAssetBusy(false);
    }
  }

  async function remove(row: WebShellRow) {
    try {
      await api.deleteWebshell(row.id);
      toast.success(`已删除 WebShell #${row.id}`);
      setConfirming(null);
      await load();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "删除失败");
    }
  }

  async function openChat(row: WebShellRow) {
    try {
      const r = await api.webshellChat(row.id);
      toast.success("已建绑定会话，正在打开…");
      window.location.href = `/chat?c=${r.conversation_id}`;
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "建会话失败");
    }
  }

  // 外网→内网移交：以这条立足点为起点建子任务（后端只放行有来源任务的会话，
  // 初始 scope 只给立足点 /32，新网段走 pending_scope 人工审批）。
  async function handoff(row: WebShellRow) {
    setHandoffBusy(true);
    try {
      const r = await api.handoffSession(String(row.id));
      toast.success(`已建内网任务 #${r.task_id}，正在打开…`);
      setHandoffTarget(null);
      window.location.href = `/function/tasks/detail?id=${r.task_id}`;
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "移交失败");
    } finally {
      setHandoffBusy(false);
    }
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-3 p-3">
      <div className="flex items-center gap-2">
        <SquareTerminalIcon className="size-4 text-muted-foreground" />
        <span className="text-sm font-medium">Shell 管理</span>
        <span className="text-xs text-muted-foreground">
          人工登记的一句话马，登记后可用终端/文件操作，也可开一个绑定它的 AI 会话
        </span>
        <div className="ml-auto flex items-center gap-2">
          <Button
            size="sm"
            variant="outline"
            onClick={() => void probeAll()}
            disabled={bulkRunning || loading || filtered.length === 0}
          >
            {bulkRunning ? <Loader2Icon className="size-3.5 animate-spin" /> : <PlugZapIcon className="size-3.5" />}
            {bulkRunning ? `探活 ${bulkDone}/${filtered.length}` : "全部探活"}
          </Button>
          <Button size="sm" variant="outline" onClick={() => void load()} disabled={loading}>
            <RefreshCwIcon className={cn("size-3.5", loading && "animate-spin")} />
            刷新
          </Button>
          <Button
            size="sm"
            onClick={() => {
              setEditing(null);
              setFormOpen(true);
            }}
          >
            <PlusIcon className="size-3.5" />
            新建 WebShell
          </Button>
        </div>
      </div>

      <div className="flex min-h-0 flex-1 gap-3">
        <Card className="flex w-80 shrink-0 flex-col overflow-hidden">
          <CardHeader className="gap-2 py-2.5">
            <CardTitle className="text-xs text-muted-foreground">台账（{filtered.length}）</CardTitle>
            <div className="flex items-center gap-1.5">
              <div className="relative min-w-0 flex-1">
                <SearchIcon className="pointer-events-none absolute left-2 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                  placeholder="搜索名称 / URL / 备注"
                  className="h-7 pl-7 text-xs"
                />
              </div>
              <Select value={statusFilter} onValueChange={setStatusFilter}>
                <SelectTrigger className="h-7 w-20 text-xs">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">全部</SelectItem>
                  <SelectItem value="alive">存活</SelectItem>
                  <SelectItem value="dead">失联</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </CardHeader>
          <CardContent className="min-h-0 flex-1 p-0">
            <ScrollArea className="h-full [&_[data-slot=scroll-area-viewport]>div]:block!">
              {loading ? (
                <div className="p-3 text-xs text-muted-foreground">加载中…</div>
              ) : rows.length === 0 ? (
                <div className="p-3 text-xs text-muted-foreground">
                  还没有登记的马。点「新建 WebShell」，填 URL 与连接口令即可（会先探针验证再登记）。
                </div>
              ) : filtered.length === 0 ? (
                <div className="p-3 text-xs text-muted-foreground">没有匹配的马（换个关键词或状态）。</div>
              ) : (
                <div className="flex flex-col">
                  {groups.map((g) => (
                    <div key={g.key} className="min-w-0">
                      <button
                        type="button"
                        onClick={() => toggleGroup(g.key)}
                        className="flex w-full items-center gap-1 border-b bg-muted/40 px-3 py-1.5 text-left text-[11px] text-muted-foreground hover:bg-muted/60"
                      >
                        <ChevronRightIcon
                          className={cn(
                            "size-3 shrink-0 transition-transform",
                            !collapsedGroups.has(g.key) && "rotate-90",
                          )}
                        />
                        <span className="min-w-0 flex-1 truncate font-medium text-foreground/80">{g.label}</span>
                        <span className="shrink-0">{g.rows.length}</span>
                      </button>
                      {!collapsedGroups.has(g.key) &&
                        g.rows.map((row) => (
                          <button
                            key={row.id}
                            type="button"
                            onClick={() => setSelectedId(String(row.id))}
                            className={cn(
                              "flex w-full min-w-0 flex-col gap-0.5 overflow-hidden border-b px-3 py-2 text-left transition-colors last:border-b-0",
                              String(row.id) === selectedId ? "bg-accent" : "hover:bg-accent/50",
                            )}
                          >
                            <div className="flex items-center gap-1.5">
                              {stateDot(row.status)}
                              <span className="min-w-0 flex-1 truncate text-sm font-medium">
                                {row.name || `#${row.id}`}
                              </span>
                              <span className="shrink-0 text-[10px] text-muted-foreground">#{row.id}</span>
                            </div>
                            <div className="truncate pl-3.5 text-xs text-muted-foreground">{row.url}</div>
                            <div className="flex flex-wrap items-center gap-1 pl-3.5 pt-0.5">
                              <Badge variant="outline" className="h-4 px-1 text-[10px] font-normal">
                                {row.lang === "phpxor" ? "php-xor（裸 body）" : row.lang || row.kind}
                              </Badge>
                              <Badge variant="outline" className="h-4 px-1 text-[10px] font-normal">
                                {row.method || "POST"}
                              </Badge>
                              {row.target_os && (
                                <Badge variant="outline" className="h-4 px-1 text-[10px] font-normal">
                                  {row.target_os}
                                </Badge>
                              )}
                              {row.exec_blocked && (
                                <Badge
                                  variant="outline"
                                  className="h-4 border-amber-500/40 px-1 text-[10px] font-normal text-amber-500"
                                  title="目标禁止 shell 执行，请在终端切到 PHP 模式"
                                >
                                  shell 禁用
                                </Badge>
                              )}
                              <span className="min-w-0 max-w-full truncate text-[10px] text-muted-foreground">
                                {fmtWhen(row.last_beat) ? `最后成功 ${fmtWhen(row.last_beat)}` : ""}
                              </span>
                            </div>
                          </button>
                        ))}
                    </div>
                  ))}
                </div>
              )}
            </ScrollArea>
          </CardContent>
        </Card>

        <div className="flex min-h-0 min-w-0 flex-1 flex-col gap-2">
          {selected ? (
            <>
              <div className="flex flex-wrap items-center gap-2">
                <span className="min-w-0 truncate text-sm font-medium">{selected.name || `#${selected.id}`}</span>
                <span className="min-w-0 truncate text-xs text-muted-foreground">{selected.url}</span>
                <div className="ml-auto flex items-center gap-1.5">
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={busyId === String(selected.id)}
                    onClick={() => void testConn(selected)}
                  >
                    <PlugZapIcon className="size-3.5" />
                    测试连接
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => {
                      setEditing(selected);
                      setFormOpen(true);
                    }}
                  >
                    <PencilIcon className="size-3.5" />
                    编辑
                  </Button>
                  <Button size="sm" variant="outline" onClick={() => void openChat(selected)}>
                    <BotIcon className="size-3.5" />用 AI 对话操作
                  </Button>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!selected.created_by_task}
                    title={
                      selected.created_by_task
                        ? "以这条立足点建一个内网横向子任务（初始 scope 仅立足点 /32）"
                        : "人工登记的会话没有来源任务，无法继承 scope，不能移交"
                    }
                    onClick={() => setHandoffTarget(selected)}
                  >
                    <NetworkIcon className="size-3.5" />移交内网
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    className="text-destructive"
                    onClick={() => setConfirming(selected)}
                  >
                    <Trash2Icon className="size-3.5" />
                  </Button>
                </div>
              </div>
              {selected.remark && <div className="text-xs text-muted-foreground">备注：{selected.remark}</div>}
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                {selected.created_by_task ? (
                  <Link
                    href={`/function/tasks/detail?id=${selected.created_by_task}`}
                    className="text-foreground underline underline-offset-2 hover:text-primary"
                  >
                    任务 #{selected.created_by_task}
                    {selected.task_goal ? ` · ${selected.task_goal}` : ""}
                  </Link>
                ) : (
                  <span>人工登记 · 未关联任务</span>
                )}
                <span>|</span>
                {Number(selected.host_asset_id) > 0 ? (
                  <Link href="/function/assets" className="text-foreground underline underline-offset-2 hover:text-primary">
                    资产 #{selected.host_asset_id}
                  </Link>
                ) : (
                  <button
                    type="button"
                    className="text-foreground underline underline-offset-2 hover:text-primary disabled:opacity-50"
                    disabled={assetBusy}
                    onClick={() => void registerAsset(selected)}
                  >
                    {assetBusy ? "登记中…" : "登记为资产"}
                  </button>
                )}
                <span>|</span>
                <span>最后成功：{fmtWhen(selected.last_beat) || "—"}</span>
              </div>
              <WebShellConsole row={selected} onChanged={() => void load()} />
            </>
          ) : (
            <Card className="flex min-h-0 flex-1 items-center justify-center">
              <div className="p-6 text-center text-sm text-muted-foreground">
                左侧选一条马开始操作；没有就点「新建 WebShell」。
              </div>
            </Card>
          )}
        </div>
      </div>

      <WebShellForm
        open={formOpen}
        onOpenChange={setFormOpen}
        editing={editing}
        onSaved={() => {
          setFormOpen(false);
          void load();
        }}
      />

      <AlertDialog open={handoffTarget !== null} onOpenChange={(o) => !o && !handoffBusy && setHandoffTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>以 WebShell #{handoffTarget?.id} 为立足点移交内网？</AlertDialogTitle>
            <AlertDialogDescription>
              会新建一个子任务，自动启动规划。初始授权范围只有立足点主机 /32：被动侦察发现的新网段会先登记为待审批，
              批准前不会主动探测；原任务的已授权 scope 只作为背景参考，不会自动继承。原任务继续独立运行。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={handoffBusy}>取消</AlertDialogCancel>
            <AlertDialogAction disabled={handoffBusy} onClick={() => handoffTarget && void handoff(handoffTarget)}>
              {handoffBusy ? "创建中…" : "移交"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={confirming !== null} onOpenChange={(o) => !o && setConfirming(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除 WebShell #{confirming?.id}？</AlertDialogTitle>
            <AlertDialogDescription>
              只删除平台里的这条登记与连接（不会去目标上删马）。已绑定它的 AI
              会话不受影响，但工具会因绑定失效而拒绝执行。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction onClick={() => confirming && void remove(confirming)}>删除</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
