"use client";

import * as React from "react";
import { BookOpenIcon, ExternalLinkIcon, SearchIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { ScrollArea } from "@/components/ui/scroll-area";
import { http } from "@/lib/api";

// CVE 语料浏览页（/system/cve）。
//
// 数据源：redteam/cve.db —— 19 万条公开 CVE（2022-2026），来自 CVEProject/cvelistV5（CC0）。
//
// 和「武器库（知识库）」/system/kb 的区别，页面上要讲清楚，否则人会以为这里的条目能直接打：
//
//   /system/kb   自己打过、验证过的 POC —— 有利用代码，能直接用
//   /system/cve  公开语料 —— 只有描述和参考链接，没有利用代码
//
// 排版约定（这一版专门调过）：
//   · 正文最低 13px，不再用 10px/11px 堆信息 —— 之前字太小、一屏挤成一坨
//   · 每条 CVE 分三层：编号行（14px）/ 描述（13px，最多 3 行）/ 参考（12px）
//   · 行间距 py-4，条目之间留白，不用密集列表
//   · 参考链接只露 2 个，多的折成 "+N 个参考"

type CveEntry = {
  id: string;
  year: number;
  vendor?: string;
  products?: string;
  published?: string;
  desc: string;
  refs?: string[];
};

type CveStatus = {
  enabled: boolean;
  total?: number;
  years?: string[];
  hint?: string;
  /** 语料在，但连接暂时关闭（同步进行中）—— 前端据此自动重试 */
  syncing?: boolean;
};

export default function CvePage() {
  const [status, setStatus] = React.useState<CveStatus | null>(null);
  const [q, setQ] = React.useState("");
  const [vendor, setVendor] = React.useState("");
  const [year, setYear] = React.useState("");
  const [items, setItems] = React.useState<CveEntry[] | null>(null);
  const [busy, setBusy] = React.useState(false);
  const [err, setErr] = React.useState("");
  // 在线增量同步
  const [syncing, setSyncing] = React.useState(false);
  const [syncMsg, setSyncMsg] = React.useState("");
  const [lastSync, setLastSync] = React.useState<string>("");
  const [autoOn, setAutoOn] = React.useState(false);
  const [autoForced, setAutoForced] = React.useState(false);

  // 拉一批条目。query 为空时后端按发布日期倒序返回最近的一批 —— 首屏就用这个，
  // 否则页面打开是空的，人以为坏了。
  const load = React.useCallback(async (params: URLSearchParams) => {
    setBusy(true);
    setErr("");
    try {
      const j = await http<{ items?: CveEntry[] }>(`/cve/search?${params.toString()}`);
      setItems(j.items ?? []);
    } catch (e) {
      setErr((e as Error).message);
      setItems([]);
    } finally {
      setBusy(false);
    }
  }, []);

  React.useEffect(() => {
    let alive = true;
    let retry: ReturnType<typeof setTimeout> | null = null;

    const pull = (attempt: number) => {
      // 走 lib/api 的 http()：自动带 Bearer token、401 时刷新重试。
      // 裸 fetch 不带认证会被 401，页面就是空的。
      http<CveStatus>("/cve/status")
        .then((j) => {
          if (!alive) return;
          setStatus(j);
          // syncing=true 表示语料文件在、连接暂时关着（同步中）。
          // 这时别显示"未附带语料"，等几秒再查一次。
          if (j.enabled && j.syncing && attempt < 20) {
            retry = setTimeout(() => pull(attempt + 1), 3000);
            return;
          }
          if (j.enabled && !j.syncing && items === null) {
            const p = new URLSearchParams();
            p.set("limit", "100");
            void load(p);
          }
        })
        .catch((e: unknown) => {
          if (alive) setStatus({ enabled: false, hint: "CVE 语料状态读取失败：" + (e as Error).message });
        });
    };
    pull(0);
    // 顺便读一下自动更新开关
    http<{ enabled: boolean; forced: boolean }>("/cve/autosync")
      .then((a) => {
        if (!alive) return;
        setAutoOn(a.enabled);
        setAutoForced(a.forced);
      })
      .catch(() => {});

    return () => {
      alive = false;
      if (retry) clearTimeout(retry);
    };
    // items 故意不进依赖：只在首屏为空时补一次加载，避免每次搜索后重复拉
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [load]);

  // 触发在线同步（拉 NVD 最近的变更）
  const doSync = React.useCallback(async () => {
    setSyncing(true);
    setSyncMsg("正在从 NVD 拉取增量，约 1~2 分钟…");
    try {
      await http("/cve/sync?days=7", { method: "POST" });
      // 轮询状态
      const timer = setInterval(async () => {
        try {
          const st = await http<{
            running: boolean;
            last_at?: string;
            last?: { fetched?: number; written?: number; skipped?: number; errors?: string[] };
          }>("/cve/sync");
          if (!st.running) {
            clearInterval(timer);
            setSyncing(false);
            if (st.last_at) setLastSync(st.last_at);
            const w = st.last?.written ?? 0;
            const f = st.last?.fetched ?? 0;
            const e = st.last?.errors ?? [];
            setSyncMsg(
              e.length
                ? `同步结束（有 ${e.length} 个错误）：拉到 ${f} 条，写入 ${w} 条。${e[0]}`
                : `同步完成：拉到 ${f} 条，写入 ${w} 条`,
            );
            // 重新加载列表
            const p = new URLSearchParams();
            p.set("limit", "100");
            void load(p);
          }
        } catch {
          clearInterval(timer);
          setSyncing(false);
          setSyncMsg("查询同步状态失败");
        }
      }, 3000);
    } catch (e) {
      setSyncing(false);
      setSyncMsg("启动同步失败：" + (e as Error).message);
    }
  }, [load]);

  // 停掉正在跑的同步
  const doStop = React.useCallback(async () => {
    setSyncMsg("正在停止…");
    try {
      await http("/cve/sync/stop", { method: "POST" });
    } catch (e) {
      setSyncMsg("停止失败：" + (e as Error).message);
    }
  }, []);

  // 切自动更新开关
  const toggleAuto = React.useCallback(async () => {
    const next = !autoOn;
    setAutoOn(next); // 先乐观更新
    try {
      await http("/cve/autosync", { method: "POST", body: JSON.stringify({ enabled: next }) });
      setSyncMsg(next ? "自动更新已开启：每天拉一次最近 2 天" : "自动更新已关闭");
    } catch (e) {
      setAutoOn(!next); // 失败回滚
      setSyncMsg("改开关失败：" + (e as Error).message);
    }
  }, [autoOn]);

  const runSearch = React.useCallback(async () => {
    const p = new URLSearchParams();
    if (q.trim()) p.set("q", q.trim());
    if (vendor.trim()) p.set("vendor", vendor.trim());
    if (year.trim()) p.set("year", year.trim());
    p.set("limit", "100");
    await load(p);
  }, [q, vendor, year, load]);

  return (
    <div data-content-padding="false" className="flex h-[calc(100svh-3rem)] flex-col overflow-hidden">
      {/* ── 头部 ───────────────────────────────────────────── */}
      <div className="border-b px-6 py-4">
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <h1 className="text-base font-semibold tracking-tight">CVE 语料</h1>
          {status?.total ? (
            <Badge variant="secondary" className="text-xs font-normal">
              {status.total.toLocaleString()} 条
            </Badge>
          ) : null}
          <div className="ml-auto flex flex-wrap items-center gap-2">
            {status?.enabled ? (
              <>
                {syncing ? (
                  <Button
                    size="sm"
                    variant="outline"
                    className="h-7 gap-1 border-red-500/40 px-2.5 text-xs text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-950/30"
                    onClick={() => doStop()}
                  >
                    停止同步
                  </Button>
                ) : (
                  <Button
                    size="sm"
                    variant="outline"
                    className="h-7 gap-1 px-2.5 text-xs"
                    onClick={() => doSync()}
                    title={lastSync ? `上次同步：${lastSync}` : "从 NVD 官方 API 拉最近 7 天的变更"}
                  >
                    更新语料
                  </Button>
                )}
                {/* 自动更新开关：开着就每天拉一次；环境变量锁定时禁用 */}
                <button
                  type="button"
                  onClick={() => !autoForced && toggleAuto()}
                  disabled={autoForced}
                  title={
                    autoForced
                      ? "被环境变量 ARTEX_CVE_AUTOSYNC 锁定"
                      : autoOn
                        ? "自动更新已开（每天一次）· 点击关闭"
                        : "自动更新已关 · 点击开启"
                  }
                  className={[
                    "h-7 rounded-md border px-2 text-xs transition-colors",
                    autoForced ? "cursor-not-allowed opacity-50" : "",
                    autoOn
                      ? "border-emerald-500/40 bg-emerald-50 text-emerald-700 dark:bg-emerald-950/30 dark:text-emerald-400"
                      : "text-muted-foreground border-border hover:bg-muted",
                  ].join(" ")}
                >
                  自动 {autoOn ? "开" : "关"}
                </button>
              </>
            ) : null}
            {(status?.years ?? []).map((y) => {
              const [yy, n] = y.split(":");
              return (
                <span
                  key={y}
                  className="text-muted-foreground border-border rounded-md border px-2 py-0.5 font-mono text-xs"
                >
                  {yy}
                  <span className="text-muted-foreground/60 ml-1">{n}</span>
                </span>
              );
            })}
          </div>
        </div>
        <p className="text-muted-foreground mt-1.5 text-xs leading-relaxed">
          公开 CVE（CVEProject/cvelistV5，CC0）· 本地离线检索，不联网 · 只有描述和参考链接，不含利用代码
        </p>
      </div>

      {status && !status.enabled ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <div className="max-w-md text-center">
            <BookOpenIcon className="text-muted-foreground mx-auto mb-3 size-8" />
            <p className="text-sm font-medium">本部署未附带 CVE 语料</p>
            <p className="text-muted-foreground mt-2 text-sm leading-relaxed">
              {status.hint || "把 cve.db 放到 redteam/ 目录下，重启 ARTEX 即可。"}
            </p>
          </div>
        </div>
      ) : (
        <>
          {/* ── 检索条 ─────────────────────────────────────── */}
          <div className="flex flex-wrap items-center gap-2 border-b px-6 py-3">
            <div className="relative min-w-[280px] flex-1">
              <SearchIcon className="text-muted-foreground pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2" />
              <Input
                className="h-9 pl-9 text-sm"
                placeholder="产品名 / 组件 / 漏洞类型，如 PAN-OS、Struts2、command injection，回车"
                value={q}
                onChange={(e) => setQ(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") runSearch();
                }}
              />
            </div>
            <Input
              className="h-9 w-36 text-sm"
              placeholder="厂商（可选）"
              value={vendor}
              onChange={(e) => setVendor(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") runSearch();
              }}
            />
            <Input
              className="h-9 w-28 text-sm"
              placeholder="年份"
              value={year}
              onChange={(e) => setYear(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") runSearch();
              }}
            />
            <Button size="sm" className="h-9 px-4 text-sm" onClick={() => runSearch()} disabled={busy}>
              {busy ? "查询中…" : "检索"}
            </Button>
          </div>

          {err ? (
            <div className="border-b bg-red-50 px-6 py-2.5 text-sm text-red-700 dark:bg-red-950/30 dark:text-red-400">
              {err}
            </div>
          ) : null}
          {syncMsg ? (
            <div className="text-muted-foreground bg-muted/50 border-b px-6 py-2 text-sm">{syncMsg}</div>
          ) : null}

          {/* ── 结果 ───────────────────────────────────────── */}
          {/* min-h-0 必须有：flex 子项默认 min-height:auto，内容一多就被撑开，
              ScrollArea 永远不出现滚动条。viewport 里那层 div 还要强制 block，
              否则 Radix 默认的 display:table 会让行宽算错。这两条和 kb 页面一致。 */}
          <ScrollArea className="min-h-0 flex-1 [&>[data-slot=scroll-area-viewport]>div]:!block">
            {items === null ? (
              <div className="text-muted-foreground p-10 text-center text-sm leading-7">
                正在加载…
              </div>
            ) : items.length === 0 ? (
              <div className="text-muted-foreground p-10 text-center text-sm leading-7">
                没有命中。换个写法试试：
                <br />
                · 产品名去掉版本号（&quot;Log4j&quot; 而不是 &quot;Log4j 2.14.1&quot;）
                <br />
                · 用厂商名（厂商填 &quot;Apache&quot;）
                <br />
                · 只留一个关键词
              </div>
            ) : (
              <div>
                <div className="text-muted-foreground bg-muted/40 sticky top-0 z-10 border-b px-6 py-2 text-xs backdrop-blur">
                  命中 {items.length} 条
                  {items.length >= 100 ? "（已截断到 100 条，加条件缩小范围）" : ""}
                </div>

                {items.map((e) => {
                  // 描述截断：公开 CVE 描述经常 500+ 字符，全展开会把列表拉成一面文字墙
                  const shortDesc = e.desc.length > 240 ? e.desc.slice(0, 240) + "…" : e.desc;
                  const refs = e.refs ?? [];
                  return (
                    <div
                      key={e.id}
                      className="border-b px-6 py-4 transition-colors last:border-b-0 hover:bg-muted/30"
                    >
                      {/* 第 1 层：编号 / 日期 / 厂商 / 产品 */}
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
                        <span className="font-mono text-sm font-semibold tracking-tight">{e.id}</span>
                        {e.published ? (
                          <span className="text-muted-foreground font-mono text-xs">{e.published}</span>
                        ) : null}
                        {e.vendor ? (
                          <Badge variant="secondary" className="text-xs font-normal">
                            {e.vendor}
                          </Badge>
                        ) : null}
                        {e.products ? (
                          <span className="text-muted-foreground text-xs">{e.products}</span>
                        ) : null}
                      </div>

                      {/* 第 2 层：描述，最多 3 行 */}
                      <p
                        className="text-foreground/85 mt-2 text-[13px] leading-6"
                        style={{
                          display: "-webkit-box",
                          WebkitLineClamp: 3,
                          WebkitBoxOrient: "vertical",
                          overflow: "hidden",
                        }}
                        title={e.desc}
                      >
                        {shortDesc}
                      </p>

                      {/* 第 3 层：参考链接 */}
                      {refs.length ? (
                        <div className="mt-2 flex flex-wrap items-center gap-x-4 gap-y-1.5">
                          {refs.slice(0, 2).map((u) => (
                            <a
                              key={u}
                              href={u}
                              target="_blank"
                              rel="noreferrer"
                              className="text-muted-foreground hover:text-foreground inline-flex max-w-[340px] items-center gap-1 truncate text-xs hover:underline"
                              title={u}
                            >
                              <ExternalLinkIcon className="size-3 shrink-0" />
                              {u.replace(/^https?:\/\//, "")}
                            </a>
                          ))}
                          {refs.length > 2 ? (
                            <span className="text-muted-foreground/70 text-xs">+{refs.length - 2} 个参考</span>
                          ) : null}
                        </div>
                      ) : null}
                    </div>
                  );
                })}
              </div>
            )}
          </ScrollArea>
        </>
      )}
    </div>
  );
}
