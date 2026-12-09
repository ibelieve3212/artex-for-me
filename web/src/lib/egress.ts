// 出口 IP / 全局代理连通性测试的前端薄封装。
//
// 后端：POST /api/settings/proxy/test → server/egress_probe.go 的 testEgressProxy。
// 请求体 {"global_proxy": "...", "probe_url": "可选"}，空 body = 只测直连；
// 永远返回 200，用 ok 字段表达结果（对齐 testWebSearch 的语义）。
//
// 为什么要单独一层：lib/types.ts 与 lib/api.ts 属于共享面（另一个代理也在改），
// 这里先把 EgressReport 系列类型与 testEgressProxy 收敛在一个文件里，等父 agent
// 把它们并进 types.ts（类型）/ api.ts（testEgressProxy）后，本文件可整段删除。

import { api, http } from "@/lib/api";
import type { Settings } from "@/lib/types";

// ---- 与 server/egress_probe.go 的 egressAttempt 对齐 ----
export interface EgressProbeAttempt {
  url: string;
  ok: boolean;
  ip?: string;
  latency_ms: number;
  error?: string;
}

// ---- egressProbeResult ----
export interface EgressProbeResult {
  ok: boolean;
  exit_ip?: string; // 外界看到的出口 IP
  via?: "direct" | "http" | "https" | "socks5";
  via_label?: string; // 中文说明，直接展示
  latency_ms: number;
  error?: string;
  probes?: EgressProbeAttempt[] | null; // 每个地址的明细（Go 可能序列化成 null）
}

// ---- egressCheck：报告里的一行（direct / global）----
export interface EgressCheck {
  key: "direct" | "global";
  label: string; // 中文说明，后端已备好
  path?: string; // 实际使用的代理地址（经 MITM 时是 MITM 端口），空 = 直连
  skipped?: boolean;
  skip_reason?: string;
  result: EgressProbeResult;
}

// ---- egressReport ----
export interface EgressReport {
  ok: boolean; // 以 ② 经全局代理为准；未配代理时看 ① 直连
  capture: boolean; // 当前是否开启流量捕获
  configured: string; // 表单值（已打码）
  agent_proxy: string; // ProxyAddr() 的实际返回值（已打码）
  checks: EgressCheck[];
  warnings?: string[]; // 需要显式提示的问题
}

// testEgressProxy 不传 global_proxy = 只测直连；probe_url 可覆盖默认探测地址（隔离网用）。
export function testEgressProxy(patch: { global_proxy?: string; probe_url?: string } = {}) {
  return http<EgressReport>("/settings/proxy/test", {
    method: "POST",
    body: JSON.stringify(patch),
  });
}

// Settings 里的 show_egress_ip 目前还没进 lib/types.ts（后端 server/manager.go 的
// settingShowEgressIP 已经落库）。这里做局部收窄，避免为了一行字段去改共享类型文件。
type EgressSettings = Settings & { show_egress_ip?: boolean };

export interface EgressSettingsState {
  enabled: boolean;
  globalProxy: string; // 已保存的 global_proxy（原值，展示前自行打码）
}

function pickState(settings: EgressSettings): EgressSettingsState {
  return {
    // 出口 IP 恒常开（后端也强制 true，见 server.go）；这里不再受设置控制。
    enabled: true,
    globalProxy: (settings.global_proxy ?? "").trim(),
  };
}

// readEgressSettings 读「是否在顶栏显示出口 IP」+ 已保存的全局代理。
// 顶栏不自己维护真相：开关状态与探测用的代理都来自这里。
export async function readEgressSettings(): Promise<EgressSettingsState> {
  return pickState((await api.settings()) as EgressSettings);
}

// saveEgressVisibility 持久化顶栏开关（PUT /api/settings 的 show_egress_ip）。
export async function saveEgressVisibility(enabled: boolean): Promise<EgressSettingsState> {
  // show_egress_ip 尚未出现在 Partial<Settings> 里，绕过一次结构检查。
  const patch = { show_egress_ip: enabled } as unknown as Partial<Settings>;
  return pickState((await api.setSettings(patch)) as EgressSettings);
}

// 顶栏挂在 MainContent 里、开关与代理地址都在设置页：用一个自定义事件把
// 「刚改过出口相关设置」即时告诉顶栏，省掉一次轮询，也不用引入 store。
// 顶栏收到事件后会重读 /api/settings 并重新探测，所以不需要携带 detail。
export const EGRESS_CHANGED_EVENT = "artex:egress-changed";

export function notifyEgressChanged() {
  if (typeof window === "undefined") return;
  window.dispatchEvent(new Event(EGRESS_CHANGED_EVENT));
}

// maskProxy 只给展示用：把 socks5://user:pass@host:1080 里的口令打掉。
// 后端返回的 configured / agent_proxy 已经打过码，但 settings.global_proxy
// 是原值，直接贴到顶栏 hover 里会把口令露出来。
export function maskProxy(raw?: string): string {
  const value = (raw ?? "").trim();
  if (!value) return "";
  try {
    const withScheme = value.includes("://") ? value : `http://${value}`;
    const url = new URL(withScheme);
    if (!url.password && !url.username) return value;
    const auth = url.username ? `${url.username}:***@` : "";
    return `${url.protocol}//${auth}${url.host}`;
  } catch {
    // 解析不了就退化成"只保留 scheme://host"：宁可少显示，也不要漏口令。
    return value.replace(/\/\/[^@/]*@/, "//***@");
  }
}
// ── 多出口 ────────────────────────────────────────────────────────────
//
// 出口列表存在 egress_proxies 表里；"当前生效"仍由 settings.global_proxy 表示。
// 切换出口 = POST /api/egress/proxies/{id}/activate，后端内部调 SetGlobalProxy，
// 所有既有流量路径自动跟着变。前端唯一要做的是把选择结果播出去（notifyEgressChanged）。

export interface EgressProxyEntry {
  id: string;
  name: string;
  url: string; // 空字符串 = 直连
  note: string;
  enabled: boolean;
  sort_order: number;
}

export interface EgressProxyList {
  items: EgressProxyEntry[];
  active_id: string; // "" = 没有通过列表选中（可能是手填的代理）
  current_url: string; // 当前真正生效的地址，可能不在列表里
}

export async function listEgressProxies(): Promise<EgressProxyList> {
  // http() 已经做了 Bearer 鉴权 + 非 2xx 抛错，这里直接拿结果。
  return http<EgressProxyList>("/egress/proxies", { method: "GET" });
}

export async function createEgressProxy(input: {
  name: string;
  url: string;
  note?: string;
}): Promise<EgressProxyEntry> {
  return http<EgressProxyEntry>("/egress/proxies", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
}

export async function updateEgressProxy(
  id: string,
  input: { name: string; url: string; note?: string; enabled?: boolean },
): Promise<EgressProxyEntry> {
  const out = await http<EgressProxyEntry>(`/egress/proxies/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
  });
  notifyEgressChanged();
  return out;
}

export async function deleteEgressProxy(id: string): Promise<void> {
  await http(`/egress/proxies/${id}`, { method: "DELETE" });
  notifyEgressChanged();
}

export async function activateEgressProxy(id: string): Promise<void> {
  await http(`/egress/proxies/${id}/activate`, { method: "POST" });
  notifyEgressChanged();
}
