"use client";

// 顶栏中部的"出口 IP"指示器。
//
// 数据来自 POST /api/settings/proxy/test（server/egress_probe.go）：
// 传已保存的 global_proxy → 报告里同时有 ① 直连 与 ② 经全局代理 两行；
// 没配代理时后端把 ② 标成 skipped 并给出 skip_reason，不会伪造结果。
// 顶栏只显示 ① 直连 的出口 IP（一行，不抢位置），细节放 hover。

import * as React from "react";

import { Globe2Icon, Loader2Icon, RefreshCwIcon, XIcon } from "lucide-react";

import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";

import {
  EGRESS_CHANGED_EVENT,
  type EgressCheck,
  type EgressProxyList,
  type EgressReport,
  listEgressProxies,
  activateEgressProxy,
  maskProxy,
  readEgressSettings,
  saveEgressVisibility,
  testEgressProxy,
} from "@/lib/egress";
import { cn } from "@/lib/utils";

type EgressIpContextValue = {
  enabled: boolean;
  isLoading: boolean;
  report: EgressReport | null;
  error: string | null;
  savedProxy: string;
  probedAt: number | null;
  probeEgress: () => Promise<EgressReport | null>;
  setEnabled: (enabled: boolean) => Promise<void>;
  proxies: EgressProxyList | null;
  loadProxies: () => Promise<void>;
  switchTo: (id: string) => Promise<void>;
};

const EgressIpContext = React.createContext<EgressIpContextValue | null>(null);

export function EgressIpProvider({ children }: { children: React.ReactNode }) {
  const [enabled, setEnabledState] = React.useState(false);
  const [savedProxy, setSavedProxy] = React.useState("");
  const [report, setReport] = React.useState<EgressReport | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [isLoading, setIsLoading] = React.useState(false);
  const [probedAt, setProbedAt] = React.useState<number | null>(null);

  // 卸载后回来的响应不再写 state；世代号让"重试追上新请求"时不出现旧结果覆盖新结果。
  const aliveRef = React.useRef(true);
  const generationRef = React.useRef(0);
  const savedProxyRef = React.useRef("");

  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  const runProbe = React.useCallback(async (proxy: string) => {
    const generation = ++generationRef.current;
    const isCurrent = () => aliveRef.current && generationRef.current === generation;
    setError(null);
    setIsLoading(true);
    try {
      // 空值 = 只测直连；有值 = 同时测 ① 直连 与 ② 经全局代理。
      const nextReport = await testEgressProxy(proxy ? { global_proxy: proxy } : {});
      if (isCurrent()) {
        setReport(nextReport);
        setProbedAt(Date.now());
      }
      return nextReport;
    } catch (cause) {
      if (isCurrent()) {
        setReport(null);
        setError(cause instanceof Error ? cause.message : "未知错误");
      }
      return null;
    } finally {
      if (isCurrent()) setIsLoading(false);
    }
  }, []);

  // 开关与代理都是后端设置：先读 /api/settings，再决定要不要探测。
  const syncFromSettings = React.useCallback(
    async ({ probe }: { probe: boolean }) => {
      try {
        const next = await readEgressSettings();
        if (!aliveRef.current) return;
        savedProxyRef.current = next.globalProxy;
        setSavedProxy(next.globalProxy);
        setEnabledState(next.enabled);
        if (!next.enabled) {
          setReport(null);
          setError(null);
          setProbedAt(null);
          return;
        }
        if (probe) void runProbe(next.globalProxy);
      } catch {
        // 顶栏探测是装饰性信息：settings 读失败就保持"未启用"，不要弹错。
      }
    },
    [runProbe],
  );

  React.useEffect(() => {
    void syncFromSettings({ probe: true });
  }, [syncFromSettings]);

  // 设置页改了开关/代理后立刻跟随，不必刷新页面。
  React.useEffect(() => {
    const resync = () => void syncFromSettings({ probe: true });
    window.addEventListener(EGRESS_CHANGED_EVENT, resync);
    const onFocus = () => {
      if (savedProxyRef.current) void syncFromSettings({ probe: true });
    };
    window.addEventListener("focus", onFocus);
    return () => {
      window.removeEventListener(EGRESS_CHANGED_EVENT, resync);
      window.removeEventListener("focus", onFocus);
    };
  }, [syncFromSettings]);

  const probeEgress = React.useCallback(() => runProbe(savedProxyRef.current), [runProbe]);

  // 出口列表（多出口切换）。与探测解耦：列表只在点开菜单时刷新，
  // 不和探针的生命周期绑在一起，避免每次探测都多打两次接口。
  const [proxies, setProxies] = React.useState<EgressProxyList | null>(null);
  const loadProxies = React.useCallback(async () => {
    try {
      setProxies(await listEgressProxies());
    } catch {
      // 列表读失败不影响顶栏的探测显示
    }
  }, []);
  const switchTo = React.useCallback(
    async (id: string) => {
      await activateEgressProxy(id);
      await loadProxies();
      // 切完立刻重探，顶栏马上反映新出口
      void runProbe("");
    },
    [loadProxies, runProbe],
  );

  const setEnabled = React.useCallback(async (nextEnabled: boolean) => {
    const next = await saveEgressVisibility(nextEnabled);
    if (!aliveRef.current) return;
    savedProxyRef.current = next.globalProxy;
    setSavedProxy(next.globalProxy);
    setEnabledState(next.enabled);
    if (!next.enabled) {
      generationRef.current += 1; // 丢掉在途结果
      setReport(null);
      setError(null);
      setProbedAt(null);
    }
  }, []);

  const value = React.useMemo(
    () => ({ enabled, isLoading, report, error, savedProxy, probedAt, probeEgress, setEnabled, proxies, loadProxies, switchTo }),
    [enabled, error, isLoading, loadProxies, probedAt, probeEgress, proxies, report, savedProxy, setEnabled, switchTo],
  );

  return <EgressIpContext.Provider value={value}>{children}</EgressIpContext.Provider>;
}

export function useEgressIp() {
  const context = React.useContext(EgressIpContext);
  if (!context) throw new Error("useEgressIp must be used within EgressIpProvider");
  return context;
}

function checkValue(check: EgressCheck | undefined): string {
  if (!check) return "未返回结果";
  if (check.skipped) return "未测试";
  if (check.result.ok) return check.result.exit_ip ?? "已连通";
  return "探测失败";
}

function DetailRow({ label, value, muted }: { label: string; value: React.ReactNode; muted?: boolean }) {
  return (
    <div className="flex items-start justify-between gap-2">
      <span className="shrink-0 text-muted-foreground">{label}</span>
      <span className={cn("min-w-0 break-words text-right font-mono", muted && "text-muted-foreground")}>{value}</span>
    </div>
  );
}

function EgressDetails({
  report,
  error,
  savedProxy,
  probedAt,
}: {
  report: EgressReport | null;
  error: string | null;
  savedProxy: string;
  probedAt: number | null;
}) {
  const direct = report?.checks.find((check) => check.key === "direct");
  const global = report?.checks.find((check) => check.key === "global");
  const warnings = report?.warnings ?? [];
  return (
    <div className="flex flex-col gap-1.5 text-xs">
      <p className="font-medium text-foreground">出口 IP 探测</p>
      {error ? <DetailRow label="错误" value={error} muted /> : null}
      <DetailRow
        label="① 直连"
        value={direct?.skipped ? "未测试" : direct ? checkValue(direct) : "—"}
        muted={!direct?.result.ok}
      />
      {direct?.result.ok ? (
        <>
          <DetailRow label="路径" value={direct.result.via_label ?? direct.result.via ?? "direct"} muted />
          <DetailRow label="延迟" value={`${direct.result.latency_ms} ms`} muted />
        </>
      ) : null}
      {global ? (
        <>
          <DetailRow
            label="② 经代理"
            value={global.skipped ? (global.skip_reason ?? "未配置") : checkValue(global)}
            muted={!global.result.ok}
          />
          {!global.skipped && global.path ? <DetailRow label="代理路径" value={maskProxy(global.path)} muted /> : null}
          {!global.skipped && global.result.ok ? (
            <DetailRow label="延迟" value={`${global.result.latency_ms} ms`} muted />
          ) : null}
        </>
      ) : savedProxy ? (
        <DetailRow label="已保存代理" value={maskProxy(savedProxy)} muted />
      ) : null}
      {report?.agent_proxy ? <DetailRow label="agent 实际出口" value={report.agent_proxy} muted /> : null}
      {warnings.length ? (
        <ul className="mt-1 list-disc space-y-1 pl-4 text-muted-foreground">
          {warnings.map((warning) => (
            <li key={warning}>{warning}</li>
          ))}
        </ul>
      ) : null}
      <p className="text-muted-foreground">
        {probedAt ? `探测于 ${new Date(probedAt).toLocaleTimeString("zh-CN")}` : "尚未探测"}
        {" · 代理连通性在「系统 → 设置 → 出口 IP」里测"}
      </p>
    </div>
  );
}

// floating=true 时脱离顶栏，改为固定悬浮在右下角（全局常驻，任务会话页也看得到）。
export function EgressIpNavbar({ floating = false }: { floating?: boolean } = {}) {
  const { enabled, isLoading, report, error, savedProxy, probedAt, probeEgress, setEnabled, proxies, loadProxies, switchTo } = useEgressIp();
  if (!enabled) return null;

  const direct = report?.checks.find((check) => check.key === "direct");
  const global = report?.checks.find((check) => check.key === "global");

  const directIp = direct && !direct.skipped && direct.result.ok ? (direct.result.exit_ip ?? "") : "";
  const proxyUsable = !!global && !global.skipped && global.result.ok;
  const proxyIp = proxyUsable ? (global?.result.exit_ip ?? "") : "";
  const hasProxy = savedProxy.trim() !== "";

  // 三态。重点是把「直连」做成显眼的告警 —— 跑任务时真实 IP 发包是最该警惕的事，
  // 原来一律中性灰，看不出流量到底走没走代理。
  type Mode = "loading" | "direct" | "proxy" | "proxy-same" | "proxy-broken";
  let mode: Mode;
  if (isLoading && !report) mode = "loading";
  else if (!hasProxy) mode = "direct";
  else if (!proxyUsable) mode = "proxy-broken";
  else if (proxyIp && directIp && proxyIp === directIp) mode = "proxy-same";
  else mode = "proxy";

  const ip = mode === "proxy" || mode === "proxy-same" ? proxyIp : directIp;

  const tone =
    mode === "direct"
      ? "border-red-500/40 bg-red-500/10 text-red-600 dark:text-red-400"
      : mode === "proxy-broken" || mode === "proxy-same"
        ? "border-amber-500/40 bg-amber-500/10 text-amber-600 dark:text-amber-400"
        : mode === "proxy"
          ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400"
          : "border-transparent text-muted-foreground";

  const label =
    mode === "direct"
      ? "直连"
      : mode === "proxy-broken"
        ? "代理不通"
        : mode === "proxy-same"
          ? "代理未改变出口"
          : mode === "proxy"
            ? "出口"
            : "";

  const hint =
    mode === "direct"
      ? "当前没有配置出口代理，所有目标流量会从本机直连出去，对端看到的就是这个 IP。"
      : mode === "proxy-broken"
        ? "配了代理但探测不通，流量实际还是直连。"
        : mode === "proxy-same"
          ? "代理通了，但出口 IP 与直连相同 —— 上游可能没生效，或代理就挂在本机。"
          : mode === "proxy"
            ? "目标流量经出口代理发出，对端看到的是这个 IP。"
            : "";

  return (
    <div
      className={cn(
        "flex min-w-0 items-center gap-2 text-sm",
        floating
          ? "fixed bottom-3 right-3 z-50 rounded-lg border bg-background/95 px-2 py-1.5 shadow-lg backdrop-blur"
          : "justify-center",
      )}
      role="status"
      aria-live="polite"
    >
        <DropdownMenu onOpenChange={(open) => { if (open) void loadProxies(); }}>
          <DropdownMenuTrigger asChild>
              <button
                type="button"
                title={hint || (error ? `出口探测失败：${error}` : "点击切换出口，悬停看详情")}
                className={cn(
                  "flex min-w-0 items-center gap-2 rounded-md border px-2 py-1.5 transition-colors",
                  tone,
                  "hover:brightness-110",
                )}
              >
                <Globe2Icon className="size-4 shrink-0" aria-hidden="true" />
                {mode === "loading" ? (
                  <span className="flex items-center gap-1">
                    <Loader2Icon className="size-3.5 animate-spin" aria-hidden="true" />
                    出口探测中…
                  </span>
                ) : ip ? (
                  <span className="min-w-0 truncate">
                    <span className="opacity-80">{label} </span>
                    <span className="font-mono font-medium tabular-nums">{ip}</span>
                  </span>
                ) : (
                  <span>出口未知</span>
                )}
              </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="center" className="w-72">
            <DropdownMenuLabel className="text-xs">切换出口</DropdownMenuLabel>
            {(proxies?.items ?? []).length === 0 ? (
              <DropdownMenuItem disabled className="text-xs">
                还没有出口，去「系统 → 设置 → 出口 IP」添加
              </DropdownMenuItem>
            ) : (
              (proxies?.items ?? []).map((item) => {
                const isActive = proxies?.active_id === item.id;
                return (
                  <DropdownMenuItem
                    key={item.id}
                    onSelect={() => void switchTo(item.id)}
                    className="flex flex-col items-start gap-0.5"
                  >
                    <span className="flex w-full items-center gap-1.5">
                      <span className="truncate text-sm">{item.name}</span>
                      {isActive ? (
                        <span className="shrink-0 rounded bg-emerald-500/15 px-1 text-[10px] text-emerald-600 dark:text-emerald-400">
                          使用中
                        </span>
                      ) : null}
                    </span>
                    <span className="truncate font-mono text-[11px] opacity-70">
                      {item.url.trim() ? maskProxy(item.url) : "直连（不使用代理）"}
                    </span>
                  </DropdownMenuItem>
                );
              })
            )}
          <DropdownMenuSeparator />
          <div className="px-2 py-1.5">
            <EgressDetails report={report} error={error} savedProxy={savedProxy} probedAt={probedAt} />
          </div>
        </DropdownMenuContent>
      </DropdownMenu>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        onClick={() => void probeEgress()}
        disabled={isLoading}
        aria-label="重新探测出口 IP"
        title="重新探测出口 IP"
      >
        <RefreshCwIcon className={cn("size-3.5", isLoading && "animate-spin")} aria-hidden="true" />
      </Button>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        onClick={() => void setEnabled(false)}
        aria-label="关闭出口 IP 显示"
        title="关闭出口 IP 显示（设置里的开关同步关闭）"
      >
        <XIcon className="size-3.5" aria-hidden="true" />
      </Button>
    </div>
  );
}

// GlobalEgressFloat：全局悬浮出口 IP 指示器。
// 挂在 layout 层，所有页面（含任务会话、C2、工具执行）常驻右下角，
// 不用再依赖顶栏是否存在。show_egress_ip 关闭时组件自身返回 null。
export function GlobalEgressFloat() {
  return <EgressIpNavbar floating />;
}
