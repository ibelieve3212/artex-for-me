package server

import (
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
)

// RoE（Rules of Engagement）授权范围模式：会话工具在**连到目标**之前用它判断
// 这个主机是否在任务登记的范围里。三态取值，空/未知一律按 warn —— 与
// guard.RoEConfig 的默认一致（宁可提示，不误拦）。
//
// 为什么会话工具需要它：webshell 会话一旦登记成功，后续每条 session_exec 都是
// 对目标的真实命令执行。范围外的 host 被登记进来（靶场扫到别家资产、跳板误连），
// 后面的动作就全打歪了。这个检查放在「连」之前，而不是「用完」之后。
const settingRoEEnforcement = "roe_enforcement"

const (
	roeModeOff    = "off"
	roeModeWarn   = "warn"
	roeModeStrict = "strict"
)

// normalizeRoEMode 把任意输入收敛成三态之一（空/未知 → warn）。
func normalizeRoEMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case roeModeOff:
		return roeModeOff
	case roeModeStrict:
		return roeModeStrict
	default:
		return roeModeWarn
	}
}

// scopeRulesFromRows 把 db 的 task_scope 行归一成 guard 的匹配规则：
// root_domain/subdomain → domain；ip(/32、/128 网段)与 cidr → cidr；icp 原样；
// keyword 保留成一条判不了的规则（而非静默丢弃 —— 丢掉等于「这任务没有任何规则」，
// matcher 会全放行）。
func scopeRulesFromRows(rows []db.TaskScope) []guard.ScopeRule {
	out := make([]guard.ScopeRule, 0, len(rows))
	for _, r := range rows {
		switch r.Kind {
		case "root_domain", "subdomain":
			if r.Domain != "" {
				out = append(out, guard.ScopeRule{Kind: "domain", Value: r.Domain})
			}
		case "ip", "cidr":
			if r.Net != "" {
				out = append(out, guard.ScopeRule{Kind: "cidr", Value: r.Net})
			}
		case "icp":
			if r.Value != "" {
				out = append(out, guard.ScopeRule{Kind: "icp", Value: r.Value})
			}
		case "keyword":
			if r.Value != "" {
				out = append(out, guard.ScopeRule{Kind: "keyword", Value: r.Value})
			}
		}
	}
	return out
}
