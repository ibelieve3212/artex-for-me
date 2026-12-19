package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"strconv"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
)

// cSegment24 是 db calcCSegment 的 server 侧小副本（避免为这一个调用导出 db 内部
// 函数）：IPv4 → /24，IPv6 → /48，非法 → ""。
func cSegment24(ipStr string) string {
	if ipStr == "" {
		return ""
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return fmt.Sprintf("%d.%d.%d.0/24", v4[0], v4[1], v4[2])
	}
	return fmt.Sprintf("%s::/48", ip.Mask(net.CIDRMask(48, 128)).String())
}

// reconRegisterPendingScope 把侦察发现的**范围外**网段登记成「待授权」，而不是
// 直接扩 scope。
//
// 为什么：内网侦察一定会扫到任务范围外的段（同网段邻居、云厂商网关、别人的机器）。
// 自动扩 scope 等于 agent 自己给自己发授权；直接丢弃又会让规划者以为那里什么都没有。
// 正确做法是登记 + 通知人工，由人决定是否扩。同一网段只登记一次（upsert 幂等）。
func (s *Server) reconRegisterPendingScope(taskID int64, ips map[string]bool) {
	as := s.m.Assets()
	if as == nil || taskID <= 0 || len(ips) == 0 {
		return
	}
	rows, err := as.ListTaskScope(taskID)
	if err != nil {
		return
	}
	matcher := guard.NewScopeMatcher(scopeRulesFromRows(rows))
	segExample := map[string]string{} // 网段 → 示例 IP（每段取第一个）
	for ip := range ips {
		if matcher.Check(ip) != guard.ScopeOut {
			continue
		}
		if seg := cSegment24(ip); seg != "" {
			if _, ok := segExample[seg]; !ok {
				segExample[seg] = ip
			}
		}
	}
	for seg, exampleIP := range segExample {
		created, err := as.UpsertPendingScopeWithSource(taskID, "cidr", seg, "侦察发现范围外网段", db.PendingSourceReconCIDR)
		if err != nil {
			log.Printf("[pendingscope] 任务 %d 登记 %s 失败: %v", taskID, seg, err)
			continue
		}
		if created {
			s.notifyPendingScope(taskID, seg, exampleIP)
		}
	}
}

// notifyPendingScope 往任务活动流写一张「新网段待授权」通知卡（仅首次登记调用，
// upsert 幂等保证不刷屏）。
func (s *Server) notifyPendingScope(taskID int64, seg, exampleIP string) {
	t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok {
		return
	}
	detail, _ := json.Marshal(map[string]any{
		"cidr": seg, "example_ip": exampleIP,
		"list_api": fmt.Sprintf("/api/tasks/%d/pending-scope", taskID),
	})
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("发现未授权网段 %s（示例 IP %s），已登记待授权；人工批准后才扩 scope", seg, exampleIP),
		Detail:  string(detail)})
}
