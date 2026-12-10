"use client";

// 内置 C2 页：监听器（HTTP Beacon / TCP Reverse）→ 会话 → 任务终端 → 事件。
//
// 设计边界：payload 只做 oneliner / 脚本文本（不做 go build 模板编译）；
// 危险任务（upload/download/exit 等）提交时后端会强制走 intercept 审批队列。

import * as React from "react";

import {
  ActivityIcon,
  BotIcon,
  CopyIcon,
  DownloadIcon,
  FileIcon,
  Loader2Icon,
  PlusIcon,
  PowerIcon,
  PowerOffIcon,
  RadioIcon,
  RefreshCwIcon,
  SkullIcon,
  Trash2Icon,
} from "lucide-react";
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
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { C2Event, C2File, C2Listener, C2Session, C2Task } from "@/lib/types";
import { cn } from "@/lib/utils";

const POLL_MS = 5000;

function kindLabel(kind: string) {
  return kind === "http_beacon" ? "HTTP Beacon" : "TCP Reverse";
}

function statusBadge(status: string) {
  const map: Record<string, string> = {
    running: "text-emerald-600",
    stopped: "text-muted-foreground",
    error: "text-rose-600",
    active: "text-emerald-600",
    dead: "text-rose-600",
    killed: "text-muted-foreground",
    success: "text-emerald-600",
    failed: "text-rose-600",
    queued: "text-amber-600",
    sent: "text-sky-600",
    running_task: "text-sky-600",
    awaiting_approval: "text-amber-600",
    blocked: "text-rose-600",
    cancelled: "text-muted-foreground",
  };
  return <span className={cn("text-xs", map[status] ?? "")}>{status}</span>;
}

function fmtTime(s?: string) {
  if (!s) return "—";
  const d = new Date(s);
  if (Number.isNaN(d.getTime())) return s;
  return d.toLocaleString();
}

// ---------------- listener form ----------------

function ListenerDialog({
  open,
  onOpenChange,
  onSaved,
}: {
  open: boolean;
  onOpenChange: (v: boolean) => void;
  onSaved: () => void;
}) {
  const [name, setName] = React.useState("");
  const [kind, setKind] = React.useState("http_beacon");
  const [host, setHost] = React.useState("127.0.0.1");
  const [port, setPort] = React.useState("8443");
  const [path, setPath] = React.useState("/updates/check");
  const [envelope, setEnvelope] = React.useState("auto");
  const [remark, setRemark] = React.useState("");
  const [start, setStart] = React.useState(true);
  const [saving, setSaving] = React.useState(false);

  async function submit() {
    if (!name.trim()) {
      toast.error("名称必填");
      return;
    }
    const p = Number(port);
    if (!Number.isInteger(p) || p < 1 || p > 65535) {
      toast.error("端口必须在 1-65535");
      return;
    }
    setSaving(true);
    try {
      const r = await api.createC2Listener({
        name: name.trim(),
        kind,
        bind_host: host.trim() || "127.0.0.1",
        bind_port: p,
        path: kind === "http_beacon" ? path.trim() || "/updates/check" : "",
        envelope,
        remark: remark.trim(),
        start,
      });
      if (r.started === false) {
        toast.warning(`已创建 #${r.id}，但启动失败：${r.error ?? "未知错误"}`);
      } else {
        toast.success(`监听器 #${r.id} 已创建${start ? "并启动" : ""}`);
      }
      onOpenChange(false);
      onSaved();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "创建失败");
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>新建监听器</DialogTitle>
          <DialogDescription>
            HTTP Beacon 由目标主动轮询；TCP Reverse 由目标主动回连。监听器密钥与 token 加密存库，界面不回显。
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-3">
          <div className="grid gap-1.5">
            <Label>名称</Label>
            <Input value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：外网入口" />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="grid gap-1.5">
              <Label>类型</Label>
              <Select value={kind} onValueChange={setKind}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="http_beacon">HTTP Beacon</SelectItem>
                  <SelectItem value="tcp_reverse">TCP Reverse</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="grid gap-1.5">
              <Label>加密信封</Label>
              <Select value={envelope} onValueChange={setEnvelope}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="auto">auto（两种都收）</SelectItem>
                  <SelectItem value="gcm">AES-256-GCM</SelectItem>
                  <SelectItem value="cbc-hmac">AES-256-CBC + HMAC（PS 5.1）</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="grid gap-1.5">
              <Label>监听地址</Label>
              <Input value={host} onChange={(e) => setHost(e.target.value)} placeholder="0.0.0.0" />
            </div>
            <div className="grid gap-1.5">
              <Label>端口</Label>
              <Input value={port} onChange={(e) => setPort(e.target.value)} inputMode="numeric" />
            </div>
          </div>
          {kind === "http_beacon" && (
            <div className="grid gap-1.5">
              <Label>Beacon 路径</Label>
              <Input value={path} onChange={(e) => setPath(e.target.value)} placeholder="/updates/check" />
            </div>
          )}
          <div className="grid gap-1.5">
            <Label>备注</Label>
            <Input value={remark} onChange={(e) => setRemark(e.target.value)} />
          </div>
          <label className="flex items-center gap-2 text-sm">
            <input type="checkbox" checked={start} onChange={(e) => setStart(e.target.checked)} />
            创建后立即启动监听
          </label>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={saving}>
            取消
          </Button>
          <Button onClick={() => void submit()} disabled={saving}>
            {saving && <Loader2Icon className="size-3.5 animate-spin" />}
            创建
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// ---------------- payload dialog ----------------

function PayloadDialog({
  listener,
  onClose,
}: {
  listener: C2Listener | null;
  onClose: () => void;
}) {
  const [os, setOs] = React.useState<"windows" | "linux">("windows");
  const [script, setScript] = React.useState("");
  const [oneliner, setOneliner] = React.useState("");
  const [loading, setLoading] = React.useState(false);

  React.useEffect(() => {
    if (!listener) return;
    setLoading(true);
    // 切换 OS 时先清空：请求失败若保留上一种 OS 的脚本，复制按钮会把旧
    // oneliner 当成新系统的发出去。
    setScript("");
    setOneliner("");
    let stale = false;
    api
      .c2Payload(String(listener.id), os)
      .then((r) => {
        if (stale) return;
        setScript(r.script);
        setOneliner(r.oneliner);
      })
      .catch((e: unknown) => {
        if (!stale) toast.error(e instanceof Error ? e.message : "payload 生成失败");
      })
      .finally(() => {
        if (!stale) setLoading(false);
      });
    return () => {
      stale = true;
    };
  }, [listener, os]);

  async function copy(text: string, label: string) {
    try {
      await navigator.clipboard.writeText(text);
      toast.success(label + "已复制");
    } catch {
      toast.error("复制失败（浏览器未授权剪贴板）");
    }
  }

  return (
    <Dialog open={!!listener} onOpenChange={(v) => !v && onClose()}>
      <DialogContent className="max-w-3xl">
        <DialogHeader>
          <DialogTitle>Payload · {listener?.name}</DialogTitle>
          <DialogDescription>
            只生成文本（oneliner / 脚本），不做二进制编译。oneliner 里包含监听器密钥与 token，注意传输渠道。
          </DialogDescription>
        </DialogHeader>
        <div className="flex items-center gap-2">
          <Select value={os} onValueChange={(v) => setOs(v as "windows" | "linux")}>
            <SelectTrigger className="w-40">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="windows">Windows</SelectItem>
              <SelectItem value="linux">Linux</SelectItem>
            </SelectContent>
          </Select>
          {loading && <Loader2Icon className="size-4 animate-spin text-muted-foreground" />}
        </div>
        <Tabs defaultValue="oneliner">
          <TabsList>
            <TabsTrigger value="oneliner">oneliner</TabsTrigger>
            <TabsTrigger value="script">完整脚本</TabsTrigger>
          </TabsList>
          <TabsContent value="oneliner" className="space-y-2">
            <Textarea readOnly className="h-40 font-mono text-xs" value={oneliner} />
            <Button size="sm" variant="outline" onClick={() => void copy(oneliner, "oneliner")}>
              <CopyIcon className="size-3.5" /> 复制
            </Button>
          </TabsContent>
          <TabsContent value="script" className="space-y-2">
            <Textarea readOnly className="h-72 font-mono text-xs" value={script} />
            <Button size="sm" variant="outline" onClick={() => void copy(script, "脚本")}>
              <CopyIcon className="size-3.5" /> 复制
            </Button>
          </TabsContent>
        </Tabs>
      </DialogContent>
    </Dialog>
  );
}

// ---------------- main page ----------------

export default function C2Page() {
  const [listeners, setListeners] = React.useState<C2Listener[]>([]);
  const [sessions, setSessions] = React.useState<C2Session[]>([]);
  const [selectedListener, setSelectedListener] = React.useState<string>("");
  const [selectedSession, setSelectedSession] = React.useState<string>("");
  const [tasks, setTasks] = React.useState<C2Task[]>([]);
  const [events, setEvents] = React.useState<C2Event[]>([]);
  const [files, setFiles] = React.useState<C2File[]>([]);
  const [loading, setLoading] = React.useState(true);
  const [busy, setBusy] = React.useState("");
  const [formOpen, setFormOpen] = React.useState(false);
  const [payloadTarget, setPayloadTarget] = React.useState<C2Listener | null>(null);
  const [confirmDelete, setConfirmDelete] = React.useState<C2Listener | null>(null);
  const [confirmDeleteSession, setConfirmDeleteSession] = React.useState<C2Session | null>(null);
  const [command, setCommand] = React.useState("");

  const loadAll = React.useCallback(async () => {
    try {
      const ls = await api.c2Listeners();
      setListeners(ls);
      setSelectedListener((cur) => (ls.some((l) => String(l.id) === cur) ? cur : String(ls[0]?.id ?? "")));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "监听器读取失败");
    } finally {
      setLoading(false);
    }
  }, []);

  const loadSessions = React.useCallback(async () => {
    try {
      const ss = await api.c2Sessions(selectedListener || undefined);
      setSessions(ss);
      setSelectedSession((cur) => (ss.some((s) => String(s.id) === cur) ? cur : String(ss[0]?.id ?? "")));
    } catch {
      /* 保留上一次 */
    }
  }, [selectedListener]);

  const loadSessionDetail = React.useCallback(async () => {
    if (!selectedSession) {
      setTasks([]);
      setEvents([]);
      setFiles([]);
      return;
    }
    try {
      const [ts, es, fs] = await Promise.all([
        api.c2Tasks(selectedSession),
        api.c2Events(selectedSession),
        api.c2Files(selectedSession),
      ]);
      setTasks(ts);
      setEvents(es);
      setFiles(fs);
    } catch {
      /* 保留上一次 */
    }
  }, [selectedSession]);

  React.useEffect(() => {
    void loadAll();
  }, [loadAll]);
  React.useEffect(() => {
    void loadSessions();
    // 新主机上线后左栏要自己出现：和任务/事件同一周期轮询。
    const t = setInterval(() => void loadSessions(), POLL_MS);
    return () => clearInterval(t);
  }, [loadSessions]);
  React.useEffect(() => {
    void loadSessionDetail();
    const t = setInterval(() => void loadSessionDetail(), POLL_MS);
    return () => clearInterval(t);
  }, [loadSessionDetail]);

  const listener = listeners.find((l) => String(l.id) === selectedListener);
  const session = sessions.find((s) => String(s.id) === selectedSession);

  async function toggleListener(l: C2Listener) {
    setBusy("listener-" + l.id);
    try {
      if (l.running) {
        await api.stopC2Listener(String(l.id));
        toast.success(`监听器 #${l.id} 已停止`);
      } else {
        await api.startC2Listener(String(l.id));
        toast.success(`监听器 #${l.id} 已启动`);
      }
      await loadAll();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "操作失败");
    } finally {
      setBusy("");
    }
  }

  async function runCommand() {
    if (!session) {
      toast.error("先选择一条在线会话");
      return;
    }
    const cmd = command.trim();
    if (!cmd) return;
    setBusy("exec");
    try {
      const r = await api.c2CreateTask(String(session.id), { type: "shell", command: cmd });
      if (r.status === "blocked") {
        toast.error(`任务被拒绝：${r.error ?? "审批未通过"}`);
      } else if (r.status === "cancelled") {
        // 审批等待期间用户点了取消：后端保留 cancelled，不能被报成「已排队」。
        toast.info(`任务 #${r.id} 已取消`);
      } else {
        toast.success(`任务 #${r.id} 已排队，等待目标下次心跳执行`);
      }
      setCommand("");
      await loadSessionDetail();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "下发失败");
    } finally {
      setBusy("");
    }
  }

  async function cancelTask(t: C2Task) {
    setBusy("cancel-" + t.id);
    try {
      await api.c2CancelTask(String(t.id));
      toast.success(`任务 #${t.id} 已取消`);
      await loadSessionDetail();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "取消失败");
    } finally {
      setBusy("");
    }
  }

  async function openChat() {
    if (!session) return;
    setBusy("chat");
    try {
      const r = await api.c2Chat(String(session.id));
      toast.success("已建绑定会话，正在打开…");
      window.location.href = `/chat?c=${r.conversation_id}`;
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "建会话失败");
    } finally {
      setBusy("");
    }
  }

  async function removeListener(l: C2Listener) {
    setBusy("del-" + l.id);
    try {
      await api.deleteC2Listener(String(l.id));
      toast.success(`监听器 #${l.id} 已删除`);
      setConfirmDelete(null);
      await loadAll();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "删除失败");
    } finally {
      setBusy("");
    }
  }

  // 删除上线会话：僵死/已终结的 implant 不删就永远留在左栏（列表只增不减）。
  // 会话下的任务与文件记录由后端级联清理。
  async function removeSession(s: C2Session) {
    setBusy("del-session-" + s.id);
    try {
      await api.deleteC2Session(String(s.id));
      toast.success(`会话 #${s.id} 已删除`);
      setConfirmDeleteSession(null);
      await loadSessions();
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "删除失败");
    } finally {
      setBusy("");
    }
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-3 p-3">
      <div className="flex items-center gap-2">
        <RadioIcon className="size-4 text-muted-foreground" />
        <span className="text-sm font-medium">C2后门</span>
        <span className="text-xs text-muted-foreground">
          监听器与上线会话；命令异步排队，目标下次心跳执行；危险任务走人工审批
        </span>
        <div className="ml-auto flex items-center gap-2">
          <Button size="sm" variant="outline" onClick={() => void loadAll()} disabled={loading}>
            <RefreshCwIcon className={cn("size-3.5", loading && "animate-spin")} />
            刷新
          </Button>
          <Button size="sm" onClick={() => setFormOpen(true)}>
            <PlusIcon className="size-3.5" />
            新建监听器
          </Button>
        </div>
      </div>

      <div className="grid min-h-0 flex-1 grid-cols-12 gap-3">
        {/* listeners */}
        <Card className="col-span-4 flex min-h-0 flex-col">
          <CardHeader className="pb-2">
            <CardTitle className="text-sm">监听器</CardTitle>
          </CardHeader>
          <ScrollArea className="min-h-0 flex-1">
            <div className="space-y-1 p-2 pt-0">
              {listeners.length === 0 && !loading && (
                <p className="p-2 text-xs text-muted-foreground">还没有监听器。</p>
              )}
              {listeners.map((l) => (
                <div
                  key={l.id}
                  className={cn(
                    "cursor-pointer rounded-md border p-2 text-xs",
                    String(l.id) === selectedListener ? "border-primary bg-accent/50" : "hover:bg-accent/30",
                  )}
                  onClick={() => setSelectedListener(String(l.id))}
                >
                  <div className="flex items-center gap-1.5">
                    <span
                      className={cn(
                        "size-2 shrink-0 rounded-full",
                        l.running ? "bg-emerald-500" : l.status === "error" ? "bg-rose-500" : "bg-neutral-400",
                      )}
                    />
                    <span className="truncate font-medium">{l.name}</span>
                    <Badge variant="outline" className="ml-auto shrink-0 text-[10px]">
                      {kindLabel(l.kind)}
                    </Badge>
                  </div>
                  <div className="mt-1 truncate text-muted-foreground">
                    {l.bind_host}:{l.bind_port}
                    {l.kind === "http_beacon" ? l.path : ""}
                  </div>
                  <div className="mt-1 flex items-center gap-1">
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 px-1.5 text-[11px]"
                      disabled={busy === "listener-" + l.id}
                      onClick={(e) => {
                        e.stopPropagation();
                        void toggleListener(l);
                      }}
                    >
                      {l.running ? <PowerOffIcon className="size-3" /> : <PowerIcon className="size-3" />}
                      {l.running ? "停止" : "启动"}
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-6 px-1.5 text-[11px]"
                      onClick={(e) => {
                        e.stopPropagation();
                        setPayloadTarget(l);
                      }}
                    >
                      <DownloadIcon className="size-3" />
                      Payload
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="ml-auto h-6 px-1.5 text-[11px] text-rose-600"
                      onClick={(e) => {
                        e.stopPropagation();
                        setConfirmDelete(l);
                      }}
                    >
                      <Trash2Icon className="size-3" />
                    </Button>
                  </div>
                  {l.last_error && <div className="mt-1 truncate text-[10px] text-rose-600">{l.last_error}</div>}
                </div>
              ))}
            </div>
          </ScrollArea>
        </Card>

        {/* sessions */}
        <Card className="col-span-3 flex min-h-0 flex-col">
          <CardHeader className="pb-2">
            <CardTitle className="text-sm">上线会话</CardTitle>
          </CardHeader>
          <ScrollArea className="min-h-0 flex-1">
            <div className="space-y-1 p-2 pt-0">
              {sessions.length === 0 && <p className="p-2 text-xs text-muted-foreground">暂无会话。</p>}
              {sessions.map((s) => (
                <div
                  key={s.id}
                  className={cn(
                    "cursor-pointer rounded-md border p-2 text-xs",
                    String(s.id) === selectedSession ? "border-primary bg-accent/50" : "hover:bg-accent/30",
                  )}
                  onClick={() => setSelectedSession(String(s.id))}
                >
                  <div className="flex items-center gap-1.5">
                    <span
                      className={cn(
                        "size-2 shrink-0 rounded-full",
                        s.status === "active" ? "bg-emerald-500" : "bg-rose-500",
                      )}
                    />
                    <span className="truncate font-medium">{s.hostname || s.implant_uuid}</span>
                    {s.is_admin && (
                      <Badge variant="secondary" className="ml-auto shrink-0 text-[10px]">
                        admin
                      </Badge>
                    )}
                  </div>
                  <div className="mt-1 truncate text-muted-foreground">
                    {s.username || "?"} · {s.os}/{s.arch}
                  </div>
                  <div className="truncate text-muted-foreground">
                    {s.external_ip} · 心跳 {fmtTime(s.last_check_in)}
                  </div>
                </div>
              ))}
            </div>
          </ScrollArea>
        </Card>

        {/* detail */}
        <Card className="col-span-5 flex min-h-0 flex-col">
          <CardHeader className="pb-2">
            <CardTitle className="flex items-center gap-2 text-sm">
              <span className="truncate">{session ? `${session.hostname || session.implant_uuid} · 任务` : "选择一条会话"}</span>
              {session && (
                <Button
                  size="sm"
                  variant="ghost"
                  className="ml-auto h-6 px-1.5 text-[11px] text-rose-600"
                  disabled={busy === "del-session-" + session.id}
                  onClick={() => setConfirmDeleteSession(session)}
                >
                  <Trash2Icon className="size-3" />
                  删除会话
                </Button>
              )}
            </CardTitle>
          </CardHeader>
          <CardContent className="flex min-h-0 flex-1 flex-col gap-2 p-2 pt-0">
            <div className="flex items-center gap-2">
              <Input
                value={command}
                onChange={(e) => setCommand(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !e.shiftKey) void runCommand();
                }}
                placeholder={session ? "输入命令，回车下发（异步）" : "先选择会话"}
                disabled={!session || session.status !== "active"}
                className="font-mono text-xs"
              />
              <Button size="sm" onClick={() => void runCommand()} disabled={!session || busy === "exec"}>
                {busy === "exec" ? <Loader2Icon className="size-3.5 animate-spin" /> : "下发"}
              </Button>
              <Button size="sm" variant="outline" onClick={() => void openChat()} disabled={!session || busy === "chat"}>
                <BotIcon className="size-3.5" />
                AI
              </Button>
            </div>

            <Tabs defaultValue="tasks" className="flex min-h-0 flex-1 flex-col">
              <TabsList className="shrink-0">
                <TabsTrigger value="tasks">
                  <ActivityIcon className="mr-1 size-3.5" />
                  任务
                </TabsTrigger>
                <TabsTrigger value="events">
                  <SkullIcon className="mr-1 size-3.5" />
                  事件
                </TabsTrigger>
                <TabsTrigger value="files">
                  <FileIcon className="mr-1 size-3.5" />
                  文件
                </TabsTrigger>
              </TabsList>
              <TabsContent value="tasks" className="min-h-0 flex-1">
                <ScrollArea className="h-full">
                  <div className="space-y-1 pr-2">
                    {tasks.length === 0 && <p className="text-xs text-muted-foreground">暂无任务。</p>}
                    {tasks.map((t) => (
                      <div key={t.id} className="rounded-md border p-2 text-xs">
                        <div className="flex items-center gap-2">
                          <span className="font-mono text-muted-foreground">#{t.id}</span>
                          <Badge variant="outline" className="text-[10px]">
                            {t.task_type}
                          </Badge>
                          {statusBadge(t.status)}
                          {t.source === "ai" && <span className="text-[10px] text-muted-foreground">AI</span>}
                          {(t.status === "queued" || t.status === "awaiting_approval") && (
                            <Button
                              size="sm"
                              variant="ghost"
                              className="ml-1 h-5 px-1.5 text-[10px] text-rose-600"
                              disabled={busy === "cancel-" + t.id}
                              onClick={() => void cancelTask(t)}
                            >
                              取消
                            </Button>
                          )}
                          <span className="ml-auto text-[10px] text-muted-foreground">{fmtTime(t.created_at)}</span>
                        </div>
                        {t.payload?.command ? (
                          <pre className="mt-1 whitespace-pre-wrap break-all font-mono text-[11px] text-sky-700 dark:text-sky-400">
                            {String(t.payload.command)}
                          </pre>
                        ) : null}
                        {(t.result_text || t.error) && (
                          <pre className="mt-1 max-h-40 overflow-auto whitespace-pre-wrap break-all rounded bg-muted p-1.5 font-mono text-[11px]">
                            {t.result_text || t.error}
                          </pre>
                        )}
                      </div>
                    ))}
                  </div>
                </ScrollArea>
              </TabsContent>
              <TabsContent value="events" className="min-h-0 flex-1">
                <ScrollArea className="h-full">
                  <div className="space-y-1 pr-2">
                    {events.length === 0 && <p className="text-xs text-muted-foreground">暂无事件。</p>}
                    {events.map((e) => (
                      <div key={e.id} className="rounded-md border p-2 text-xs">
                        <div className="flex items-center gap-2">
                          <Badge variant={e.level === "info" ? "outline" : "secondary"} className="text-[10px]">
                            {e.level}
                          </Badge>
                          <span className="text-muted-foreground">{e.category}</span>
                          <span className="ml-auto text-[10px] text-muted-foreground">{fmtTime(e.created_at)}</span>
                        </div>
                        <div className="mt-1">{e.message}</div>
                      </div>
                    ))}
                  </div>
                </ScrollArea>
              </TabsContent>
              <TabsContent value="files" className="min-h-0 flex-1">
                <ScrollArea className="h-full">
                  <div className="space-y-1 pr-2">
                    {files.length === 0 && (
                      <p className="text-xs text-muted-foreground">暂无文件。上传/下载任务完成后会在这里留档。</p>
                    )}
                    {files.map((f) => (
                      <div key={f.id} className="rounded-md border p-2 text-xs">
                        <div className="flex items-center gap-2">
                          <Badge variant="outline" className="text-[10px]">
                            {f.direction === "download" ? "下载" : "上传"}
                          </Badge>
                          <span className="truncate font-mono">{f.remote_path || f.local_path}</span>
                          <span className="ml-auto shrink-0 text-[10px] text-muted-foreground">
                            {f.size_bytes} B · {fmtTime(f.created_at)}
                          </span>
                        </div>
                        {f.local_path && (
                          <div className="mt-1 truncate font-mono text-[10px] text-muted-foreground">{f.local_path}</div>
                        )}
                        {f.sha256 && (
                          <div className="mt-0.5 truncate font-mono text-[10px] text-muted-foreground">sha256 {f.sha256}</div>
                        )}
                      </div>
                    ))}
                  </div>
                </ScrollArea>
              </TabsContent>
            </Tabs>
          </CardContent>
        </Card>
      </div>

      <ListenerDialog open={formOpen} onOpenChange={setFormOpen} onSaved={() => void loadAll()} />
      <PayloadDialog listener={payloadTarget} onClose={() => setPayloadTarget(null)} />

      <AlertDialog open={!!confirmDeleteSession} onOpenChange={(v) => !v && setConfirmDeleteSession(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除会话 #{confirmDeleteSession?.id}？</AlertDialogTitle>
            <AlertDialogDescription>
              会删除这条上线会话及其任务/文件记录。目标机器上的植入体本身不会被卸载（它之后仍会尝试回连，
              因监听器不再登记该 UUID 而失效）。此操作不可撤销。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => confirmDeleteSession && void removeSession(confirmDeleteSession)}
              className="bg-rose-600 hover:bg-rose-700"
            >
              删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={!!confirmDelete} onOpenChange={(v) => !v && setConfirmDelete(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除监听器 #{confirmDelete?.id}？</AlertDialogTitle>
            <AlertDialogDescription>
              会先停止监听，再删除记录；该监听器下的会话与任务会级联删除。此操作不可撤销。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => confirmDelete && void removeListener(confirmDelete)}
              className="bg-rose-600 hover:bg-rose-700"
            >
              删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
