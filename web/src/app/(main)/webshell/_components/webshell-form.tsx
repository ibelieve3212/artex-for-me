"use client";

// 新建/编辑 WebShell 的对话框。新建会先探针验证（马型/目标系统探测）再登记，
// 探测失败会在对话框里如实报错、不落库。

import * as React from "react";

import { toast } from "sonner";

import { Button } from "@/components/ui/button";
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
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { api } from "@/lib/api";
import type { WebShellRow } from "@/lib/types";

type FormState = {
  name: string;
  url: string;
  password: string;
  lang: string;
  method: string;
  cmd_param: string;
  encoding: string;
  target_os: string;
  remark: string;
  /** 关联任务 id（字符串空 = 不关联/全局）；人工登记的马可挂到发现它的任务上。 */
  task_id: string;
};

const empty: FormState = {
  name: "",
  url: "",
  password: "",
  lang: "auto",
  method: "POST",
  cmd_param: "",
  encoding: "auto",
  target_os: "",
  remark: "",
  task_id: "",
};

export function WebShellForm({
  open,
  onOpenChange,
  editing,
  onSaved,
}: {
  open: boolean;
  onOpenChange: (v: boolean) => void;
  editing: WebShellRow | null;
  onSaved: () => void;
}) {
  const [form, setForm] = React.useState<FormState>(empty);
  const [saving, setSaving] = React.useState(false);
  const [err, setErr] = React.useState("");
  const [tasks, setTasks] = React.useState<{ id: string; name?: string; goal?: string }[]>([]);

  React.useEffect(() => {
    if (!open) return;
    setErr("");
    api
      .tasks()
      .then((r) => setTasks(r.tasks))
      .catch(() => {});
    setForm(
      editing
        ? {
            name: editing.name ?? "",
            url: editing.url ?? "",
            password: "",
            lang: editing.lang ?? "auto",
            method: editing.method ?? "POST",
            cmd_param: editing.cmd_param ?? "",
            encoding: editing.encoding ?? "auto",
            target_os: editing.target_os ?? "",
            remark: editing.remark ?? "",
            task_id: editing.created_by_task ? String(editing.created_by_task) : "",
          }
        : empty,
    );
  }, [open, editing]);

  const set = <K extends keyof FormState>(k: K, v: FormState[K]) => setForm((cur) => ({ ...cur, [k]: v }));
  // 自定义 XOR 马：POST 裸 body，不用表单字段/GET/字段名/响应编码。
  const isXor = form.lang === "phpxor";
  const keyBytes = React.useMemo(() => new TextEncoder().encode(form.password).length, [form.password]);

  async function submit() {
    if (!form.url.trim()) {
      setErr("URL 必填");
      return;
    }
    if (isXor && form.password !== "" && keyBytes !== 16) {
      setErr("XOR 密钥必须正好 16 字节（例如 7cc6f0827163d5f2）");
      return;
    }
    if (isXor && !editing && form.password === "") {
      setErr("自定义 XOR 马需要填写 16 字节密钥");
      return;
    }
    setSaving(true);
    setErr("");
    try {
      const payload = {
        ...form,
        url: form.url.trim(),
        task_id: form.task_id ? Number(form.task_id) : 0,
      };
      if (editing) {
        const r = await api.updateWebshell(editing.id, payload);
        toast.success(r.reprobed ? "已保存并重新探测通过" : "已保存");
      } else {
        const r = await api.createWebshell(payload);
        toast.success(`登记成功：#${r.id} · ${r.shell_type ?? r.kind}${r.platform ? ` · ${r.platform}` : ""}`);
        if (r.roe_warning) toast.warning(r.roe_warning);
      }
      onSaved();
    } catch (e: unknown) {
      const msg = e instanceof Error ? e.message : "保存失败";
      setErr(msg);
      toast.error(msg);
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>{editing ? `编辑 WebShell #${editing.id}` : "新建 WebShell"}</DialogTitle>
          <DialogDescription>
            {editing
              ? "改了 URL/口令/马型/方式/编码/目标系统会重新探测验证；只改名称/备注则直接保存。"
              : "先探针验证马型与目标系统，成功才登记；口令加密存储、界面不回显。"}
          </DialogDescription>
        </DialogHeader>

        <div className="grid grid-cols-2 gap-3">
          <div className="col-span-2 flex flex-col gap-1.5">
            <Label htmlFor="ws-url">URL（含协议）</Label>
            <Input
              id="ws-url"
              value={form.url}
              onChange={(e) => set("url", e.target.value)}
              placeholder="http://target/shell.php"
            />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ws-name">名称</Label>
            <Input
              id="ws-name"
              value={form.name}
              onChange={(e) => set("name", e.target.value)}
              placeholder="例如：主站后台马"
            />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ws-pass">
              {isXor ? "XOR 密钥（16 字节）" : "连接口令"}
              {editing ? "（留空 = 不改）" : ""}
            </Label>
            <Input
              id="ws-pass"
              type="password"
              value={form.password}
              onChange={(e) => set("password", e.target.value)}
              placeholder={isXor ? "例如 7cc6f0827163d5f2" : "菜刀式：即 POST 字段名（默认 cmd）"}
            />
          </div>

          <div className="flex flex-col gap-1.5">
            <Label>马型</Label>
            <Select
              value={form.lang}
              onValueChange={(v) => {
                set("lang", v);
                if (v === "phpxor") {
                  set("method", "POST");
                  set("cmd_param", "");
                  set("encoding", "auto");
                }
              }}
            >
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">auto（自动探测）</SelectItem>
                <SelectItem value="php">php（eval 一句话）</SelectItem>
                <SelectItem value="phpcmd">phpcmd（PHP 命令执行马）</SelectItem>
                <SelectItem value="jsp">jsp</SelectItem>
                <SelectItem value="aspx">aspx</SelectItem>
                <SelectItem value="phpxor">php-xor（自定义裸 body）</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label>请求方式</Label>
            <Select value={form.method} onValueChange={(v) => set("method", v)} disabled={isXor}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="POST">POST（默认）</SelectItem>
                <SelectItem value="GET">GET（参数在查询串）</SelectItem>
              </SelectContent>
            </Select>
          </div>

          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ws-cmdparam">命令字段名（可选）</Label>
            <Input
              id="ws-cmdparam"
              value={form.cmd_param}
              onChange={(e) => set("cmd_param", e.target.value)}
              disabled={isXor}
              placeholder={isXor ? "自定义 XOR 不使用字段名" : "留空 = 菜刀式单字段；填 cmd = 传统双字段马"}
            />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label>响应编码</Label>
            <Select value={form.encoding} onValueChange={(v) => set("encoding", v)} disabled={isXor}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">auto（非 UTF-8 按 GB18030 兜底）</SelectItem>
                <SelectItem value="utf-8">utf-8</SelectItem>
                <SelectItem value="gbk">gbk</SelectItem>
                <SelectItem value="gb18030">gb18030</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label>目标系统</Label>
            <Select value={form.target_os || "auto"} onValueChange={(v) => set("target_os", v === "auto" ? "" : v)}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">自动（按马型/探测）</SelectItem>
                <SelectItem value="linux">linux</SelectItem>
                <SelectItem value="windows">windows</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {isXor && (
            <div className="col-span-2 rounded-md border bg-muted/40 p-3 text-xs leading-relaxed text-muted-foreground">
              自定义协议：POST <span className="font-mono">裸 body</span>（不是表单），
              body = base64( "junk|" + PHP代码 逐字节 XOR 密钥[(i+1)&amp;15] )；Header 带 Host 与
              Content-Type: application/octet-stream，Connection: close；响应按 UTF-8 / latin-1
              解析（不做解密）。请求间隔强制 ≥ 4 秒（目标按 /24 封禁），失败不自动重试。
            </div>
          )}
          <div className="flex flex-col gap-1.5">
            <Label>关联任务（可选）</Label>
            <Select value={form.task_id || "none"} onValueChange={(v) => set("task_id", v === "none" ? "" : v)}>
              <SelectTrigger>
                <SelectValue placeholder="不关联（全局）" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="none">不关联（全局）</SelectItem>
                {tasks.map((t) => (
                  <SelectItem key={t.id} value={t.id}>
                    #{t.id} {t.name || t.goal || ""}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="ws-remark">备注</Label>
            <Input
              id="ws-remark"
              value={form.remark}
              onChange={(e) => set("remark", e.target.value)}
              placeholder="来源/权限/注意事项"
            />
          </div>
        </div>

        {err && (
          <Textarea
            readOnly
            value={err}
            className="max-h-28 min-h-16 resize-none border-destructive/40 text-xs text-destructive"
          />
        )}

        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={saving}>
            取消
          </Button>
          <Button onClick={() => void submit()} disabled={saving}>
            {saving ? (editing ? "保存并探测…" : "探测并登记…") : "保存"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
