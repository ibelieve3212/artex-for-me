"use client";

import * as React from "react";

import Link from "next/link";

import { AlertTriangleIcon, ShieldAlertIcon } from "lucide-react";

import { api, type SystemResources } from "@/lib/api";
import { startSmartPoll } from "@/lib/poll";

/**
 * 顶栏系统背压徽章：当后端进入 elevated（降速）或 critical（暂停新意图派发）时
 * 实时提示触发原因（CPU / 容器内存 / 磁盘），让用户一眼分辨「主动保护限流」与「异常假死」。
 * 正常态不占任何空间；查询失败静默。
 */
export function PressureBadge() {
  const [res, setRes] = React.useState<SystemResources | null>(null);

  React.useEffect(() => {
    let alive = true;
    const stop = startSmartPoll(async () => {
      try {
        const snap = await api.systemResources();
        if (alive) setRes(snap);
      } catch {
        // 静默：避免短暂网络抖动在顶栏刷错。
      }
    }, 5000);
    return () => {
      alive = false;
      stop();
    };
  }, []);

  const level = res?.pressure?.level;
  if (!level || level === "normal") return null;

  const reasons = res?.pressure?.reasons ?? [];
  const isCritical = level === "critical";
  const hasDisk = reasons.some((r) => r.includes("磁盘"));
  const href = hasDisk ? "/storage" : "/dashboard";
  const label = isCritical ? "过载保护·暂停派发" : "高负载·已降速";
  const detail = reasons.length > 0 ? reasons.join(" / ") : label;

  return (
    <Link
      href={href}
      title={`${label}（${detail}）—— 点击查看详情`}
      className={
        isCritical
          ? "inline-flex items-center gap-1.5 rounded-full bg-destructive px-2.5 py-1 font-medium text-destructive-foreground text-xs transition-opacity hover:opacity-90"
          : "inline-flex items-center gap-1.5 rounded-full bg-amber-500/15 px-2.5 py-1 font-medium text-amber-700 text-xs ring-1 ring-amber-500/40 transition-opacity hover:opacity-90 dark:text-amber-300"
      }
    >
      {isCritical ? (
        <span className="relative flex size-1.5">
          <span className="absolute inline-flex size-full animate-ping rounded-full bg-destructive-foreground opacity-75" />
          <span className="relative inline-flex size-1.5 rounded-full bg-destructive-foreground" />
        </span>
      ) : null}
      {isCritical ? <ShieldAlertIcon className="size-3.5" /> : <AlertTriangleIcon className="size-3.5" />}
      <span className="hidden md:inline">
        {label}
        {reasons.length > 0 ? ` · ${reasons[0]}` : ""}
      </span>
      <span className="md:hidden">{isCritical ? "过载保护" : "高负载"}</span>
    </Link>
  );
}
