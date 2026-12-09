"use client";

// 任务页顶部的系统资源条。
//
// 定位：状态指示器，不是主视觉。任务页的主体是表格，顶部这一条只回答一个
// 问题——「现在这台机器还扛得住吗」。所以用细进度条 + 百分比，不用环形图
// （环形图在小尺寸下弧长差异看不清，反而要占 80px 高度）。
//
// 颜色分级：<60 绿 / 60-85 黄 / >85 红。跑到红就要考虑减并发或清任务。
//
// 数据源与仪表盘同一份（GET /api/system/resources，后端 12 点滚动历史），
// 5 秒轮询，和仪表盘一致。

import * as React from "react";

import { CpuIcon, HardDriveIcon, MemoryStickIcon } from "lucide-react";

import { api, type SystemResources } from "@/lib/api";
import { cn } from "@/lib/utils";

function tone(pct: number): { bar: string; text: string } {
  if (pct >= 85) return { bar: "bg-red-500", text: "text-red-500" };
  if (pct >= 60) return { bar: "bg-amber-500", text: "text-amber-500" };
  return { bar: "bg-emerald-500", text: "text-emerald-500" };
}

function fmtBytes(n: number): string {
  if (!n || n <= 0) return "-";
  const gb = n / 1024 / 1024 / 1024;
  if (gb >= 1) return gb.toFixed(gb >= 10 ? 0 : 1) + " GB";
  return (n / 1024 / 1024).toFixed(0) + " MB";
}

function Metric({
  icon,
  label,
  pct,
  detail,
}: {
  icon: React.ReactNode;
  label: string;
  pct: number;
  detail: string;
}) {
  const t = tone(pct);
  const v = Number.isFinite(pct) ? Math.max(0, Math.min(100, pct)) : 0;
  return (
    <div className="flex items-center gap-2" title={`${label} ${v.toFixed(0)}%${detail ? " · " + detail : ""}`}>
      <span className="text-muted-foreground flex items-center gap-1 text-xs whitespace-nowrap">
        {icon}
        {label}
      </span>
      <span className="bg-muted relative h-1.5 w-16 shrink-0 overflow-hidden rounded-full">
        <span
          className={cn("absolute inset-y-0 left-0 rounded-full transition-all duration-500", t.bar)}
          style={{ width: `${v}%` }}
        />
      </span>
      <span className={cn("w-9 shrink-0 text-right font-mono text-xs font-semibold tabular-nums", t.text)}>
        {v.toFixed(0)}%
      </span>
    </div>
  );
}

export function TaskResourceBar({ className }: { className?: string }) {
  const [res, setRes] = React.useState<SystemResources | null>(null);

  React.useEffect(() => {
    let alive = true;
    const load = async () => {
      try {
        const r = await api.systemResources();
        if (alive) setRes(r);
      } catch {
        /* 静默：资源条失败不该打扰任务操作 */
      }
    };
    void load();
    const iv = setInterval(load, 5000);
    return () => {
      alive = false;
      clearInterval(iv);
    };
  }, []);

  if (!res) {
    return (
      <div className={cn("text-muted-foreground hidden items-center gap-1 text-xs md:flex", className)}>
        资源读取中…
      </div>
    );
  }

  const cpu = res.cpu?.percent ?? 0;
  const mem = res.memory?.percent ?? 0;
  const disk = res.disk?.percent ?? 0;

  return (
    <div className={cn("hidden items-center gap-5 md:flex", className)}>
      <Metric
        icon={<CpuIcon className="size-3.5" aria-hidden="true" />}
        label="CPU"
        pct={cpu}
        detail={res.cpu?.cores ? res.cpu.cores + " 核" : ""}
      />
      <Metric
        icon={<MemoryStickIcon className="size-3.5" aria-hidden="true" />}
        label="内存"
        pct={mem}
        detail={
          res.memory?.total
            ? `${fmtBytes(res.memory.used)} / ${fmtBytes(res.memory.total)}`
            : ""
        }
      />
      <Metric
        icon={<HardDriveIcon className="size-3.5" aria-hidden="true" />}
        label="磁盘"
        pct={disk}
        detail={res.disk?.path ?? ""}
      />
    </div>
  );
}
