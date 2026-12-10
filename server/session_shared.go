// session_shared.go 提供 WebShell 管理 / 内置 C2 两块功能共用的会话侧小工具。
//
// 这两个功能是从改版移植来的，它们原本依赖改版 server 里分散在 auth.go /
// intranet.go 的几个符号；原仓库没有 intranet.go（内网会话那套没移植），
// 而 webshell.go 与 c2_server.go 又确实要用到其中三样：
//   - intranetSessionsReady：路由级前置，会话子系统未就绪时写 503；
//   - sessionItem：会话台账行的 Web 投影（绝不带 secret）；
//   - sessionProbeTimeout：人工探活统一超时；
//   - parseAccessToken：从请求头取 token 并验签，用于审计留痕取操作人。
//
// 所以集中放这里，而不是把整份 intranet.go 搬进来（那份含大量未移植的路由）。
package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/session"
)

// intranetSessionsReady 是路由级前置：会话子系统（DB/注册表）未就绪时写 503。
func (s *Server) intranetSessionsReady(w http.ResponseWriter) bool {
	if s.sessStore == nil || s.sessReg == nil {
		writeErr(w, 503, "会话子系统未就绪(DB 未连接)")
		return false
	}
	return true
}

// sessionItem 是台账行的 Web 投影：不含 secret（连接密码/加密密钥不出 server）。
// platform / exec_blocked 在 secret JSON 里（探测指纹）；解析失败只缺字段，不影响列表。
func sessionItem(rec *db.SessionRecord) map[string]any {
	item := map[string]any{
		"id": rec.ID, "kind": rec.Kind, "url": rec.URL, "lang": rec.Lang,
		"host_asset_id": rec.HostAssetID, "status": rec.Status,
		"last_beat": rec.LastBeat, "created_at": rec.CreatedAt,
		"created_by_task": rec.CreatedByTask, "created_by_intent": rec.CreatedByIntent,
	}
	var sec session.Secret
	if err := json.Unmarshal(rec.Secret, &sec); err == nil {
		if sec.Platform != "" {
			item["platform"] = sec.Platform
		}
		if sec.ExecBlocked {
			item["exec_blocked"] = true
		}
	}
	return item
}

// sessionProbeTimeout 是人工探活（Test 探针）的统一超时。
const sessionProbeTimeout = 10 * time.Second

// lookupLiveSession 从进程内注册表取实时会话对象（执行/文件操作必须先拿到它）。
func (s *Server) lookupLiveSession(id int64) (session.Session, error) {
	sess, ok := s.sessReg.Get(id)
	if !ok {
		return nil, fmt.Errorf("会话 %d 不在注册表(未登记/已删除/进程重启后恢复失败)", id)
	}
	return sess, nil
}

// parseAccessToken 从 Authorization 头取 token 并验签，返回 claims（供审计取操作人）。
// 与 parseJWT 等价，只是把 bool 换成 error，方便调用方直接 return。
func parseAccessToken(tokenStr string, key []byte) (*authClaimsView, error) {
	claims, ok := parseJWT(tokenStr, key)
	if !ok || claims == nil {
		return nil, errInvalidToken
	}
	return &authClaimsView{Subject: claims.Subject}, nil
}
