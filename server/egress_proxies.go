package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// egressActiveKey 记录"当前选中的出口 id"。空 = 没选过 / 手工填的代理。
const egressActiveKey = "active_egress_id"

type egressProxyReq struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Note      string `json:"note"`
	Enabled   *bool  `json:"enabled"`
	SortOrder *int   `json:"sort_order"`
}

// egressList 返回出口列表 + 当前生效的地址。
//
//	GET /api/egress/proxies
func (s *Server) egressList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	items, err := pg.ListEgressProxies()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []db.EgressProxy{}
	}
	activeID := ""
	if v, ok, _ := pg.GetSetting(egressActiveKey); ok {
		activeID = strings.TrimSpace(v)
	}
	writeJSON(w, 200, map[string]any{
		"items":     items,
		"active_id": activeID,
		// 当前真正生效的地址（可能来自手工配置，不一定在列表里）
		"current_url": s.m.GlobalProxy(),
	})
}

// egressCreate 新增出口。
//
//	POST /api/egress/proxies
func (s *Server) egressCreate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req egressProxyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	sortOrder := 0
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	item, err := pg.CreateEgressProxy(req.Name, req.URL, req.Note, sortOrder)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 201, item)
}

// egressUpdate 修改出口。
//
//	PUT /api/egress/proxies/{id}
func (s *Server) egressUpdate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id <= 0 {
		writeErr(w, 400, "bad id")
		return
	}
	old, err := pg.GetEgressProxy(id)
	if err != nil || old == nil {
		writeErr(w, 404, "出口不存在")
		return
	}
	var req egressProxyReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	enabled := old.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	sortOrder := old.SortOrder
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	item, err := pg.UpdateEgressProxy(id, req.Name, req.URL, req.Note, enabled, sortOrder)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 改的正好是当前生效的那个 → 立刻把新地址推给 manager，否则要等重启才生效。
	if cur, ok, _ := pg.GetSetting(egressActiveKey); ok && strings.TrimSpace(cur) == strconv.FormatInt(id, 10) {
		if err := s.m.SetGlobalProxy(item.URL); err != nil {
			writeErr(w, 400, "出口已保存，但生效失败: "+err.Error())
			return
		}
	}
	writeJSON(w, 200, item)
}

// egressDelete 删除出口。
//
//	DELETE /api/egress/proxies/{id}
func (s *Server) egressDelete(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id <= 0 {
		writeErr(w, 400, "bad id")
		return
	}
	// 删的正好是当前生效的那个 → 先清掉 active 标记，但不动 global_proxy
	// （用户可能还想继续用那个地址；突然断掉代理比留着更危险）。
	if cur, ok, _ := pg.GetSetting(egressActiveKey); ok && strings.TrimSpace(cur) == strconv.FormatInt(id, 10) {
		_ = pg.SetSetting(egressActiveKey, "")
	}
	if err := pg.DeleteEgressProxy(id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": id})
}

// egressActivate 切换当前出口。
//
//	POST /api/egress/proxies/{id}/activate
//
// 这是整个多出口功能的核心：把选中那条的 url 写回 settings.global_proxy，
// 所有既有流量路径（agent bash env / WebFetch / MITM 上游）自动跟着变。
func (s *Server) egressActivate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id <= 0 {
		writeErr(w, 400, "bad id")
		return
	}
	item, err := pg.GetEgressProxy(id)
	if err != nil || item == nil {
		writeErr(w, 404, "出口不存在")
		return
	}
	if err := s.m.SetGlobalProxy(item.URL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := pg.SetSetting(egressActiveKey, strconv.FormatInt(id, 10)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"active_id": strconv.FormatInt(id, 10), "current_url": s.m.GlobalProxy()})
}
