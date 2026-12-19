"use client";

import * as React from "react";

import { GaugeIcon, InfinityIcon, ShieldBanIcon, ShieldCheckIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { api } from "@/lib/api";
import type { Settings } from "@/lib/types";

interface Props {
  settings: Settings | null;
  loaded: boolean;
  onUpdated: (s: Settings) => void;
}

// 运行期风控与并发闸门卡片：把全局命令并发、排队上限、暴力破解拦截、无休止运行
// 放到系统配置页里直接改、改完即时生效。若容器环境变量显式锁定某一项，该项
// 只读并标「环境变量锁定」，避免出现「点了保存却不生效」的困惑。
export function RuntimePolicyCard({ settings, loaded, onUpdated }: Props) {
  const [cmdConcurrency, setCmdConcurrency] = React.useState("8");
  const [cmdQueueLimit, setCmdQueueLimit] = React.useState("0");
  const [bruteBlock, setBruteBlock] = React.useState(true);
  const [endlessRun, setEndlessRun] = React.useState(false);
  const [endlessAllow, setEndlessAllow] = React.useState(true);
  const [scopeAutoApprove, setScopeAutoApprove] = React.useState(true);
  const [scopeAutoMax, setScopeAutoMax] = React.useState("10");
  const [savingLimits, setSavingLimits] = React.useState(false);
  const [savingSwitch, setSavingSwitch] = React.useState(false);
  const [savingScope, setSavingScope] = React.useState(false);

  const locked = settings?.runtime_env_locked ?? {};
  const lane = settings?.cmd_lane;

  React.useEffect(() => {
    if (!settings) return;
    if (typeof settings.cmd_concurrency === "number") setCmdConcurrency(String(settings.cmd_concurrency));
    if (typeof settings.cmd_queue_limit === "number") setCmdQueueLimit(String(settings.cmd_queue_limit));
    if (typeof settings.brute_force_block === "boolean") setBruteBlock(settings.brute_force_block);
    if (typeof settings.endless_run === "boolean") setEndlessRun(settings.endless_run);
    if (typeof settings.endless_allow === "boolean") setEndlessAllow(settings.endless_allow);
    if (typeof settings.scope_auto_approve_enabled === "boolean") {
      setScopeAutoApprove(settings.scope_auto_approve_enabled);
    }
    if (typeof settings.scope_auto_approve_max === "number") {
      setScopeAutoMax(String(settings.scope_auto_approve_max));
    }
  }, [settings]);

  const saveLimits = () => {
    const conc = Number(cmdConcurrency);
    const queue = Number(cmdQueueLimit);
    if (!Number.isInteger(conc) || conc < 0) {
      toast.error("全局命令并发上限必须是 ≥ 0 的整数（0=自动 CPU×2）");
      return;
    }
    if (!Number.isInteger(queue) || queue < 0) {
      toast.error("排队上限必须是 ≥ 0 的整数（0=不限）");
      return;
    }
    setSavingLimits(true);
    const patch: Partial<Settings> = {};
    if (!locked.cmd_concurrency) patch.cmd_concurrency = conc;
    if (!locked.cmd_queue_limit) patch.cmd_queue_limit = queue;
    api
      .setSettings(patch)
      .then((s) => {
        onUpdated(s);
        toast.success("已保存全局命令并发与排队上限（即时生效）");
      })
      .catch((e) => toast.error("保存失败：" + (e as Error).message))
      .finally(() => setSavingLimits(false));
  };

  const toggleBool = (
    key: "brute_force_block" | "endless_run" | "endless_allow",
    next: boolean,
    setLocal: (v: boolean) => void,
    label: string,
  ) => {
    setLocal(next);
    setSavingSwitch(true);
    api
      .setSettings({ [key]: next } as Partial<Settings>)
      .then((s) => {
        onUpdated(s);
        toast.success(`${label}${next ? "已开启" : "已关闭"}（即时生效）`);
      })
      .catch((e) => {
        setLocal(!next);
        toast.error("保存失败：" + (e as Error).message);
      })
      .finally(() => setSavingSwitch(false));
  };

  const saveScopePolicy = (nextEnabled?: boolean) => {
    const enabled = nextEnabled ?? scopeAutoApprove;
    const maxN = Number(scopeAutoMax);
    if (!Number.isInteger(maxN) || maxN < 1 || maxN > 200) {
      toast.error("单任务自动授权上限需为 1 到 200 之间的整数");
      return;
    }
    if (nextEnabled !== undefined) setScopeAutoApprove(nextEnabled);
    setSavingScope(true);
    api
      .setSettings({
        scope_auto_approve_enabled: enabled,
        scope_auto_approve_max: maxN,
      })
      .then((s) => {
        onUpdated(s);
        toast.success("已保存 Planner 范围自动授权策略（即时生效）");
      })
      .catch((e) => {
        if (nextEnabled !== undefined) setScopeAutoApprove(!nextEnabled);
        toast.error("保存失败：" + (e as Error).message);
      })
      .finally(() => setSavingScope(false));
  };

  const EnvLockBadge = ({ field }: { field: string }) =>
    locked[field] ? (
      <Badge variant="secondary" className="text-[11px] font-normal">
        环境变量锁定
      </Badge>
    ) : null;

  return (
    <>
      <Card className="mb-4 break-inside-avoid md:mb-6">
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <GaugeIcon className="size-4" />
            全局命令并发与排队闸门
          </CardTitle>
          <CardDescription>
            跨所有任务与 Agent 的全局命令并发上限（保护目标侧与本机进程表，区别于单任务的 Work Agent
            数）。填 <b>0</b> 表示自动（CPU 核数 × 2）；排队上限填 <b>0</b> 表示不限。保存后立即生效。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="flex flex-col gap-1.5">
              <div className="flex items-center gap-2">
                <Label htmlFor="cmd-concurrency" className="text-sm font-normal">
                  并发上限（0 = 自动）
                </Label>
                <EnvLockBadge field="cmd_concurrency" />
              </div>
              <Input
                id="cmd-concurrency"
                type="number"
                min={0}
                className="font-mono text-sm"
                value={cmdConcurrency}
                disabled={!loaded || savingLimits || !!locked.cmd_concurrency}
                onChange={(e) => setCmdConcurrency(e.target.value)}
              />
            </div>
            <div className="flex flex-col gap-1.5">
              <div className="flex items-center gap-2">
                <Label htmlFor="cmd-queue-limit" className="text-sm font-normal">
                  排队上限（0 = 不限）
                </Label>
                <EnvLockBadge field="cmd_queue_limit" />
              </div>
              <Input
                id="cmd-queue-limit"
                type="number"
                min={0}
                className="font-mono text-sm"
                value={cmdQueueLimit}
                disabled={!loaded || savingLimits || !!locked.cmd_queue_limit}
                onChange={(e) => setCmdQueueLimit(e.target.value)}
              />
            </div>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="text-xs text-muted-foreground">
              {lane
                ? `实时闸门：在跑 ${lane.in_use}/${lane.max} · 排队 ${lane.waiting}${lane.queue_cap > 0 ? `/${lane.queue_cap}` : ""} · 峰值 ${lane.peak} · 拒绝 ${lane.rejected_total}`
                : "实时闸门状态加载中…"}
            </div>
            <Button
              onClick={saveLimits}
              disabled={!loaded || savingLimits || (!!locked.cmd_concurrency && !!locked.cmd_queue_limit)}
            >
              保存
            </Button>
          </div>
        </CardContent>
      </Card>

      <Card className="mb-4 break-inside-avoid md:mb-6">
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldBanIcon className="size-4" />
            暴力破解拦截
          </CardTitle>
          <CardDescription>
            默认开启。拦截口令/目录字典爆破（hydra、medusa、ffuf、gobuster 等）及大范围本地循环尝试；
            少量样本验证（≤ 5 次）仍然放行。切换后对下一条命令即时生效。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex items-center justify-between gap-4">
          <div className="flex items-center gap-2">
            <span className="text-sm text-muted-foreground">
              {bruteBlock ? "已开启 · 拦截爆破工具与大循环，≤5 次样本放行" : "已关闭 · 不拦截爆破命令"}
            </span>
            <EnvLockBadge field="brute_force_block" />
          </div>
          <Switch
            checked={bruteBlock}
            disabled={!loaded || savingSwitch || !!locked.brute_force_block}
            onCheckedChange={(v) => toggleBool("brute_force_block", v, setBruteBlock, "暴力破解拦截")}
          />
        </CardContent>
      </Card>

      <Card className="mb-4 break-inside-avoid md:mb-6">
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <InfinityIcon className="size-4" />
            无休止运行（全局默认与熔断）
          </CardTitle>
          <CardDescription>
            无休止运行开启时，任务忽略超时预算且不因停滞自动收尾，仅人工停止才结束。单个任务可在任务页单独覆盖
            （跟随默认 / 开启 / 关闭）；下方的<b>全局熔断</b>优先级最高，关闭后强制所有任务按有限预算运行。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          <div className="flex items-center justify-between gap-4">
            <div className="flex flex-col gap-0.5">
              <div className="flex items-center gap-2">
                <span className="text-sm">新建任务默认无休止运行</span>
                <EnvLockBadge field="endless_run" />
              </div>
              <span className="text-xs text-muted-foreground">
                {endlessRun ? "已开启 · 未单独设置的任务将持续运行直至手动停止" : "已关闭 · 任务按超时预算自动收尾"}
              </span>
            </div>
            <Switch
              checked={endlessRun}
              disabled={!loaded || savingSwitch || !!locked.endless_run}
              onCheckedChange={(v) => toggleBool("endless_run", v, setEndlessRun, "默认无休止运行")}
            />
          </div>
          <div className="flex items-center justify-between gap-4 border-t pt-3">
            <div className="flex flex-col gap-0.5">
              <div className="flex items-center gap-2">
                <span className="text-sm">允许无休止运行（全局熔断）</span>
                <EnvLockBadge field="endless_allow" />
              </div>
              <span className="text-xs text-muted-foreground">
                {endlessAllow
                  ? "未熔断 · 允许任务级与全局默认生效"
                  : "已熔断 · 强制所有任务按有限预算收尾（压过任务级设置）"}
              </span>
            </div>
            <Switch
              checked={endlessAllow}
              disabled={!loaded || savingSwitch || !!locked.endless_allow}
              onCheckedChange={(v) => toggleBool("endless_allow", v, setEndlessAllow, "允许无休止运行")}
            />
          </div>
        </CardContent>
      </Card>

      <Card className="mb-4 break-inside-avoid md:mb-6">
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldCheckIcon className="size-4" />
            Planner 范围护栏式自动授权
          </CardTitle>
          <CardDescription>
            默认开启。Planner 主动调用 <code>add_task_scope</code> 并给出理由时，对非公共云/CDN
            的域名和单 IP 在单任务配额内自动放行（标记为「自动授权」，可随时在任务总览移出）。
            CIDR 网段、公共设施域名、系统自动拦截的 /24 及超出上限的请求仍进入人工待授权队列。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-3">
          <div className="flex items-center justify-between gap-4">
            <span className="text-sm text-muted-foreground">
              {scopeAutoApprove ? "已开启 · 满足护栏条件的 Planner 申请直接放行" : "已关闭 · 跨基线范围申请全部走人工审批"}
            </span>
            <Switch
              checked={scopeAutoApprove}
              disabled={!loaded || savingScope}
              onCheckedChange={(v) => saveScopePolicy(v)}
            />
          </div>
          <div className="flex flex-wrap items-end justify-between gap-3 border-t pt-3">
            <div className="flex flex-col gap-1.5">
              <Label htmlFor="scope-auto-max" className="text-sm font-normal">
                单任务自动放行上限（1–200）
              </Label>
              <Input
                id="scope-auto-max"
                type="number"
                min={1}
                max={200}
                className="w-36 font-mono text-sm"
                value={scopeAutoMax}
                disabled={!loaded || savingScope}
                onChange={(e) => setScopeAutoMax(e.target.value)}
              />
            </div>
            <Button size="sm" onClick={() => saveScopePolicy()} disabled={!loaded || savingScope}>
              保存上限
            </Button>
          </div>
        </CardContent>
      </Card>
    </>
  );
}
