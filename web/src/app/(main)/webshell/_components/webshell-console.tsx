"use client";

// WebShell 工作台：终端（执行命令）+ 文件（列目录/读/写）。
// 全部走既有 /api/sessions/{id}/* 接口——与内网页的会话操作是同一套链路。

import * as React from "react";

import {
  CornerDownLeftIcon,
  DownloadIcon,
  FileIcon,
  FolderIcon,
  FolderPlusIcon,
  HistoryIcon,
  Loader2Icon,
  PencilIcon,
  RefreshCwIcon,
  Trash2Icon,
  UploadIcon,
} from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ScrollArea } from "@/components/ui/scroll-area";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { SessionFsEntry, WebShellRow, WebshellCommand } from "@/lib/types";
import { cn } from "@/lib/utils";

type TermEntry = { cmd: string; out: string; ok: boolean; ms: number };

function toBase64(s: string): string {
  const bytes = new TextEncoder().encode(s);
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin);
}

function joinPath(base: string, name: string, _isDir: boolean, sep: string): string {
  const trimmed = base.replace(/[\\/]+$/, "");
  return `${trimmed}${sep}${name}`;
}

function bytesToBase64(buf: ArrayBuffer): string {
  const bytes = new Uint8Array(buf);
  let bin = "";
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(bin);
}

function fmtBytes(n: number): string {
  if (n < 1024) return `${n}B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)}KB`;
  return `${(n / 1024 / 1024).toFixed(1)}MB`;
}

function fmtStamp(s: string): string {
  const d = new Date(s);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleString("zh-CN", { month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" });
}

export function WebShellConsole({ row, onChanged }: { row: WebShellRow; onChanged: () => void }) {
  const [tab, setTab] = React.useState("term");

  // ---- 终端 ----
  const [history, setHistory] = React.useState<TermEntry[]>([]);
  const [cmd, setCmd] = React.useState("");
  const [timeoutSec, setTimeoutSec] = React.useState(30);
  const [running, setRunning] = React.useState(false);
  // shell：session_exec；php：session_eval（safe_mode 目标唯一可行通道）
  const [mode, setMode] = React.useState<"shell" | "php">("shell");
  // 服务端持久化历史（新→旧）+ ↑/↓ 游标（-1 = 不在翻历史）
  const [saved, setSaved] = React.useState<WebshellCommand[]>([]);
  const [histIdx, setHistIdx] = React.useState(-1);
  const [histOpen, setHistOpen] = React.useState(false);
  const [histTick, setHistTick] = React.useState(0);

  React.useEffect(() => {
    setHistory([]);
    setCmd("");
    setSaved([]);
    setHistIdx(-1);
    setHistOpen(false);
    setPath(row.target_os === "windows" ? "C:\\" : "/");
    setMode(row.exec_blocked ? "php" : "shell");
    // 换马时重置工作台状态（终端历史/文件路径）
  }, [row.id, row.target_os]);

  // 命令历史从服务端加载（刷新/换设备后仍在）。
  React.useEffect(() => {
    let alive = true;
    api
      .webshellHistory(row.id, 100)
      .then((items) => {
        if (alive) setSaved(items);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [row.id, histTick]);

  async function run() {
    const c = cmd.trim();
    if (!c || running) return;
    setRunning(true);
    try {
      if (mode === "php") {
        const r = await api.sessionEval(row.id, c, timeoutSec);
        setHistory((h) => [...h, { cmd: c, out: r.stdout || "（无输出）", ok: true, ms: r.ms }]);
      } else {
        const r = await api.sessionExec(row.id, c, timeoutSec);
        const out = [r.stdout, r.stderr].filter((x) => x && x.length > 0).join("\n");
        setHistory((h) => [
          ...h,
          {
            cmd: c,
            out: out || (r.error ? `（执行错误：${r.error}）` : "（无输出）"),
            ok: !r.error && !r.timed_out,
            ms: r.ms,
          },
        ]);
        if (r.timed_out) toast.warning(`命令超时（${timeoutSec}s）`);
        if (r.error) toast.error(r.error);
      }
      setCmd("");
    } catch (e: unknown) {
      const msg = e instanceof Error ? e.message : "执行失败";
      setHistory((h) => [...h, { cmd: c, out: msg, ok: false, ms: 0 }]);
      toast.error(msg);
    } finally {
      setRunning(false);
      setHistIdx(-1);
      setHistTick((t) => t + 1); // 重新拉一次服务端历史
    }
  }

  async function clearHistory() {
    if (saved.length === 0) return;
    try {
      await api.clearWebshellHistory(row.id);
      setSaved([]);
      setHistOpen(false);
      toast.success("历史已清空");
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "清空失败");
    }
  }

  // ---- 文件 ----
  const [path, setPath] = React.useState(row.target_os === "windows" ? "C:\\" : "/");
  const [entries, setEntries] = React.useState<SessionFsEntry[] | null>(null);
  const [listing, setListing] = React.useState(false);
  const [filePath, setFilePath] = React.useState("");
  const [fileContent, setFileContent] = React.useState("");
  const [fileNote, setFileNote] = React.useState("");
  const [fileBusy, setFileBusy] = React.useState(false);
  const [uploading, setUploading] = React.useState(false);
  const uploadRef = React.useRef<HTMLInputElement | null>(null);
  const sep = row.target_os === "windows" ? "\\" : "/";
  // phpxor 每请求强制 4 秒间隔，大文件传输会按块排队，所以单独收紧上限。
  const rateLimited = row.lang === "phpxor";
  const uploadLimit = rateLimited ? 1 << 20 : 16 << 20;
  const downloadLimit = rateLimited ? 1 << 20 : 32 << 20;

  async function listDir(target?: string) {
    const p = (target ?? path).trim();
    setListing(true);
    try {
      const items = await api.sessionList(row.id, p);
      setEntries(items);
      setPath(p);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "列目录失败");
    } finally {
      setListing(false);
    }
  }

  async function readFile(p: string) {
    setFileBusy(true);
    try {
      const r = await api.sessionRead(row.id, p);
      setFilePath(p);
      if (r.content_base64) {
        setFileContent("");
        setFileNote("二进制内容（不在文本框展示，避免误改）");
      } else {
        setFileContent(r.content ?? "");
        setFileNote(r.truncated ? "内容过长已截断（保存会覆盖整文件，谨慎）" : "");
      }
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "读取失败");
    } finally {
      setFileBusy(false);
    }
  }

  async function uploadFile(file: File) {
    if (file.size > uploadLimit) {
      toast.error(`文件 ${fmtBytes(file.size)} 超过上限 ${fmtBytes(uploadLimit)}${rateLimited ? "（该协议 4 秒/请求，按块排队）" : ""}`);
      return;
    }
    setUploading(true);
    try {
      const b64 = bytesToBase64(await file.arrayBuffer());
      const target = joinPath(path, file.name, false, sep);
      const r = await api.sessionWrite(row.id, target, b64);
      toast.success(`已上传 ${file.name}（${r.bytes} 字节）→ ${target}`);
      await listDir(path);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "上传失败");
    } finally {
      setUploading(false);
      if (uploadRef.current) uploadRef.current.value = "";
    }
  }

  async function downloadFile(p: string, size?: number) {
    if (size && size > downloadLimit) {
      toast.error(`文件 ${fmtBytes(size)} 超过下载上限 ${fmtBytes(downloadLimit)}${rateLimited ? "（该协议 4 秒/请求）" : ""}`);
      return;
    }
    setFileBusy(true);
    try {
      const blob = await api.sessionDownload(row.id, p);
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = p.split(/[\\/]/).pop() || "download.bin";
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "下载失败");
    } finally {
      setFileBusy(false);
    }
  }

  function dirOf(p: string): string {
    const i = Math.max(p.lastIndexOf("/"), p.lastIndexOf("\\"));
    if (i > 0) return p.slice(0, i);
    return sep === "\\" ? p.slice(0, 3) : "/";
  }

  async function makeDir() {
    const name = window.prompt("新建目录（相对当前路径）", "newdir");
    if (!name || !name.trim()) return;
    const target = joinPath(path, name.trim(), true, sep);
    setFileBusy(true);
    try {
      await api.sessionFileOp(row.id, "mkdir", target);
      toast.success(`已创建目录 ${target}`);
      await listDir(path);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "创建目录失败");
    } finally {
      setFileBusy(false);
    }
  }

  async function renameEntry(p: string) {
    const oldName = p.split(/[\\/]/).pop() || p;
    const name = window.prompt("重命名为", oldName);
    if (!name || !name.trim() || name.trim() === oldName) return;
    const target = joinPath(dirOf(p), name.trim(), true, sep);
    setFileBusy(true);
    try {
      await api.sessionFileOp(row.id, "rename", p, target);
      toast.success(`已重命名 → ${target}`);
      await listDir(path);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "重命名失败");
    } finally {
      setFileBusy(false);
    }
  }

  async function deleteEntry(p: string, isDir: boolean) {
    if (!window.confirm(`删除 ${p}？${isDir ? "（目录必须为空）" : ""}`)) return;
    setFileBusy(true);
    try {
      await api.sessionFileOp(row.id, "delete", p);
      toast.success(`已删除 ${p}`);
      await listDir(path);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "删除失败");
    } finally {
      setFileBusy(false);
    }
  }

  async function writeFile() {
    if (!filePath.trim()) {
      toast.error("先填要写入的路径");
      return;
    }
    setFileBusy(true);
    try {
      const r = await api.sessionWrite(row.id, filePath.trim(), toBase64(fileContent));
      toast.success(`已写入 ${r.bytes} 字节 → ${filePath.trim()}`);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : "写入失败");
    } finally {
      setFileBusy(false);
    }
  }

  return (
    <Tabs value={tab} onValueChange={setTab} className="flex min-h-0 flex-1 flex-col gap-0">
      <TabsList className="w-fit">
        <TabsTrigger value="term">终端</TabsTrigger>
        <TabsTrigger value="files">文件</TabsTrigger>
      </TabsList>

      <TabsContent value="term" className="flex min-h-0 flex-1 flex-col gap-2 pt-2">
        <Card className="flex min-h-0 flex-1 flex-col overflow-hidden bg-black/40 p-0">
          <ScrollArea className="min-h-0 flex-1">
            <div className="flex flex-col gap-2 p-3 font-mono text-xs">
              {history.length === 0 && (
                <div className="text-muted-foreground">
                  还没有执行记录。输入命令回车即可（目标系统按探测结果：
                  {row.target_os || row.platform || "未知"}）。
                </div>
              )}
              {history.map((h, i) => (
                <div key={i} className="flex flex-col gap-0.5">
                  <div className="flex items-center gap-1.5 text-emerald-400">
                    <span className="shrink-0">$</span>
                    <span className="min-w-0 whitespace-pre-wrap break-all">{h.cmd}</span>
                    <span className="ml-auto shrink-0 text-[10px] text-muted-foreground">{h.ms}ms</span>
                  </div>
                  <pre
                    className={cn(
                      "m-0 max-h-72 overflow-auto whitespace-pre-wrap break-all",
                      h.ok ? "text-foreground/90" : "text-rose-400",
                    )}
                  >
                    {h.out}
                  </pre>
                </div>
              ))}
            </div>
          </ScrollArea>
        </Card>
        {histOpen && (
          <Card className="max-h-44 shrink-0 overflow-hidden p-0">
            <div className="flex items-center gap-2 border-b px-3 py-1.5 text-xs">
              <span className="font-medium">执行历史</span>
              <span className="text-muted-foreground">最近 {saved.length} 条</span>
              <Button size="sm" variant="ghost" className="ml-auto h-6 px-2 text-xs" onClick={() => void clearHistory()}>
                <Trash2Icon className="size-3" />
                清空
              </Button>
            </div>
            <ScrollArea className="h-32">
              {saved.length === 0 ? (
                <div className="p-3 text-xs text-muted-foreground">暂无历史。</div>
              ) : (
                <div className="flex flex-col">
                  {saved.map((h) => (
                    <button
                      key={h.id}
                      type="button"
                      onClick={() => {
                        setCmd(h.command);
                        setHistOpen(false);
                      }}
                      className="flex items-center gap-2 border-b px-3 py-1.5 text-left text-xs last:border-b-0 hover:bg-accent/50"
                    >
                      <span className="w-24 shrink-0 text-[10px] text-muted-foreground">{fmtStamp(h.created_at)}</span>
                      <span className={cn("min-w-0 flex-1 truncate font-mono", !h.ok && "text-rose-400")}>{h.command}</span>
                      <span className="shrink-0 text-[10px] text-muted-foreground">{h.ms}ms</span>
                    </button>
                  ))}
                </div>
              )}
            </ScrollArea>
          </Card>
        )}
        {row.exec_blocked && (
          <div className="text-xs text-amber-500">
            目标禁止 shell 执行（safe_mode_exec_dir）：请切到 PHP 模式；session_exec 会直接返回明确错误。
          </div>
        )}
        <div className="flex items-center gap-2">
          <div className="flex shrink-0 overflow-hidden rounded-md border">
            <button
              type="button"
              onClick={() => setMode("shell")}
              disabled={running}
              className={cn("px-2 py-1 text-xs", mode === "shell" ? "bg-primary text-primary-foreground" : "hover:bg-accent")}
            >
              Shell
            </button>
            <button
              type="button"
              onClick={() => setMode("php")}
              disabled={running}
              className={cn("px-2 py-1 text-xs", mode === "php" ? "bg-primary text-primary-foreground" : "hover:bg-accent")}
            >
              PHP
            </button>
          </div>
          <Input
            value={cmd}
            onChange={(e) => {
              setHistIdx(-1);
              setCmd(e.target.value);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey) {
                e.preventDefault();
                void run();
                return;
              }
              if (e.key === "ArrowUp") {
                e.preventDefault();
                if (saved.length === 0) return;
                const next = Math.min(histIdx + 1, saved.length - 1);
                setHistIdx(next);
                setCmd(saved[next]?.command ?? "");
              } else if (e.key === "ArrowDown") {
                e.preventDefault();
                const next = histIdx - 1;
                setHistIdx(next);
                setCmd(next < 0 ? "" : (saved[next]?.command ?? ""));
              }
            }}
            placeholder={
              mode === "php"
                ? "echo PHP_VERSION;（PHP 代码，不带 <?php）"
                : row.target_os === "windows"
                  ? "whoami /all"
                  : "id; uname -a"
            }
            className="font-mono"
            disabled={running}
          />
          <Select onValueChange={(v) => setCmd(v)}>
            <SelectTrigger className="w-28">
              <SelectValue placeholder="常用命令" />
            </SelectTrigger>
            <SelectContent>
              {(row.target_os === "windows"
                ? ["whoami /all", "systeminfo", "ipconfig /all", "dir C:\\", "type C:\\Windows\\win.ini", "set"]
                : ["id; uname -a", "whoami; hostname", "pwd; ls -la", "cat /etc/passwd", "cat /etc/hosts", "env | sort"]
              ).map((c) => (
                <SelectItem key={c} value={c} className="font-mono text-xs">
                  {c}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button
            variant="outline"
            onClick={() => setHistOpen((v) => !v)}
            title="服务端持久化的执行历史（↑/↓ 可翻）"
          >
            <HistoryIcon className="size-3.5" />
            历史{saved.length > 0 ? ` ${saved.length}` : ""}
          </Button>
          <Select value={String(timeoutSec)} onValueChange={(v) => setTimeoutSec(Number(v))}>
            <SelectTrigger className="w-24">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {[10, 30, 60, 120, 300].map((s) => (
                <SelectItem key={s} value={String(s)}>
                  {s}s
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button onClick={() => void run()} disabled={running || !cmd.trim()}>
            <CornerDownLeftIcon className="size-3.5" />
            执行
          </Button>
        </div>
      </TabsContent>

      <TabsContent value="files" className="flex min-h-0 flex-1 flex-col gap-2 pt-2">
        <div className="flex items-center gap-2">
          <Input
            value={path}
            onChange={(e) => setPath(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && void listDir()}
            placeholder={row.target_os === "windows" ? "C:\\Windows" : "/etc"}
            className="font-mono"
          />
          <Button variant="outline" onClick={() => void listDir()} disabled={listing}>
            <RefreshCwIcon className={cn("size-3.5", listing && "animate-spin")} />
            列出
          </Button>
          <input
            ref={uploadRef}
            type="file"
            hidden
            onChange={(e) => {
              const f = e.target.files?.[0];
              if (f) void uploadFile(f);
            }}
          />
          <Button variant="outline" onClick={() => uploadRef.current?.click()} disabled={uploading || listing}>
            {uploading ? <Loader2Icon className="size-3.5 animate-spin" /> : <UploadIcon className="size-3.5" />}
            上传
          </Button>
          <Button variant="outline" onClick={() => void makeDir()} disabled={fileBusy || listing}>
            <FolderPlusIcon className="size-3.5" />
            新建目录
          </Button>
        </div>
        <Card className="max-h-64 min-h-24 overflow-hidden p-0">
          <ScrollArea className="h-full">
            {entries === null ? (
              <div className="p-3 text-xs text-muted-foreground">填路径后点「列出」。</div>
            ) : entries.length === 0 ? (
              <div className="p-3 text-xs text-muted-foreground">空目录。</div>
            ) : (
              <div className="flex flex-col">
                {entries.map((ent) => (
                  <div
                    key={ent.name}
                    role="button"
                    tabIndex={0}
                    className="flex cursor-pointer items-center gap-2 border-b px-3 py-1.5 text-left text-xs last:border-b-0 hover:bg-accent/50"
                    onClick={() =>
                      ent.is_dir
                        ? void listDir(joinPath(path, ent.name, true, sep))
                        : void readFile(joinPath(path, ent.name, false, sep))
                    }
                    onKeyDown={(e) => {
                      if (e.key === "Enter" || e.key === " ") {
                        e.preventDefault();
                        ent.is_dir
                          ? void listDir(joinPath(path, ent.name, true, sep))
                          : void readFile(joinPath(path, ent.name, false, sep));
                      }
                    }}
                  >
                    {ent.is_dir ? (
                      <FolderIcon className="size-3.5 shrink-0 text-amber-400" />
                    ) : (
                      <FileIcon className="size-3.5 shrink-0 text-muted-foreground" />
                    )}
                    <span className="min-w-0 flex-1 truncate font-mono">{ent.name}</span>
                    {!ent.is_dir && (
                      <Badge variant="outline" className="h-4 shrink-0 px-1 text-[10px] font-normal">
                        {fmtBytes(ent.size)}
                      </Badge>
                    )}
                    {!ent.is_dir && (
                      <button
                        type="button"
                        title="下载"
                        className="shrink-0 rounded p-0.5 text-muted-foreground hover:bg-background hover:text-foreground"
                        onClick={(e) => {
                          e.stopPropagation();
                          void downloadFile(joinPath(path, ent.name, false, sep), ent.size);
                        }}
                      >
                        <DownloadIcon className="size-3.5" />
                      </button>
                    )}
                    <button
                      type="button"
                      title="重命名"
                      className="shrink-0 rounded p-0.5 text-muted-foreground hover:bg-background hover:text-foreground"
                      onClick={(e) => {
                        e.stopPropagation();
                        void renameEntry(joinPath(path, ent.name, true, sep));
                      }}
                    >
                      <PencilIcon className="size-3.5" />
                    </button>
                    <button
                      type="button"
                      title="删除"
                      className="shrink-0 rounded p-0.5 text-muted-foreground hover:bg-background hover:text-destructive"
                      onClick={(e) => {
                        e.stopPropagation();
                        void deleteEntry(joinPath(path, ent.name, true, sep), ent.is_dir);
                      }}
                    >
                      <Trash2Icon className="size-3.5" />
                    </button>
                  </div>
                ))}
              </div>
            )}
          </ScrollArea>
        </Card>

        <div className="flex items-center gap-2">
          <Input
            value={filePath}
            onChange={(e) => setFilePath(e.target.value)}
            placeholder="要读/写的文件路径"
            className="font-mono"
          />
          <Button variant="outline" onClick={() => void readFile(filePath)} disabled={fileBusy || !filePath.trim()}>
            读取
          </Button>
          <Button onClick={() => void writeFile()} disabled={fileBusy || !filePath.trim()}>
            写入
          </Button>
        </div>
        {fileNote && <div className="text-xs text-amber-500">{fileNote}</div>}
        <div className="text-[11px] text-muted-foreground">
          上传上限 {fmtBytes(uploadLimit)} / 下载上限 {fmtBytes(downloadLimit)}
          {rateLimited ? "（该协议 4 秒/请求，按 64KB 分块排队，大文件会很慢）" : ""}
        </div>
        <Textarea
          value={fileContent}
          onChange={(e) => setFileContent(e.target.value)}
          placeholder="文件内容（读取后在这里显示/编辑，「写入」会按 UTF-8 整文件覆盖）"
          className="min-h-32 flex-1 resize-none font-mono text-xs"
        />
      </TabsContent>
    </Tabs>
  );
}
