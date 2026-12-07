package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/goaltext"
	"github.com/Autumn-27/norma/llm"
)

// 破甲模式（operator-authored directive）的服务端部分。
//
// 取值与语义：
//   - settings.armor_enabled        总开关（默认关）
//   - settings.armor_prompt         全局文本；空 = 不注入（与关掉总开关等价）
//   - settings.armor_preset_active  当前生效的预设 id（人工改文本后清空）
//
// 两道闸（总开关 + 文本非空）在这里判，角色闸在 agent 包里判（本包注入 resolver）。
// guard/intercept 的审批闸与 RoE 授权范围是引擎层的拦截，与破甲模式无关，
// 不受其影响 —— 这是产品边界，不是实现细节。
const (
	settingArmorEnabled      = "armor_enabled"
	settingArmorPrompt       = "armor_prompt"
	settingArmorPresetActive = "armor_preset_active"
	// settingArmorFallbackProfile 是「主模型全部重试失败后接管」的兜底 profile。
	// 通常指向本地无对齐模型（ollama / vllm 之类），它不会因措辞拒答。
	settingArmorFallbackProfile = "armor_fallback_profile"
)

// armorGoalMarker 是破甲被拼进任务 goal 时用的分隔标记（见 armorGoal）。
// 展示层必须把它之后的内容切掉：那是平台内部策略，落进 UI 就等于把破甲 prompt
// 直接暴露给使用者。
const armorGoalMarker = "【运营方配置"

// goalForDisplay 返回适合列表/监控展示的 goal：剥掉破甲段并按字符截断。
// 需要原文的地方（任务详情编辑、报告导出）继续用 t.Goal，不要换成本函数。
func goalForDisplay(goal string, maxRunes int) string {
	s := strings.TrimSpace(goal)
	if i := strings.Index(s, armorGoalMarker); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	if maxRunes > 0 {
		if r := []rune(s); len(r) > maxRunes {
			s = string(r[:maxRunes]) + "…"
		}
	}
	return s
}

// ArmorTextRaw 返回破甲正文，只看「总开关 + 文本非空」两道。
// 用途：API 入口把破甲合并进任务定义（goal），让 planner 也拿到语境。
func (m *Manager) ArmorTextRaw() string {
	if m == nil || m.pg == nil {
		return ""
	}
	if !m.pg.GetBool(settingArmorEnabled, false) {
		return ""
	}
	txt, ok, err := m.pg.GetSetting(settingArmorPrompt)
	if err != nil || !ok {
		return ""
	}
	return strings.TrimSpace(txt)
}

// ArmorPromptFor 是注入给 agent 包的解析器：总开关 + 文本非空时返回待注入文本。
// agent 包每次构建系统提示时调用，所以改完即时生效；角色闸由 agent 包判
// （planner / goals 永不注入）。
func (m *Manager) ArmorPromptFor(agentKey string) string {
	if m == nil || m.pg == nil || strings.TrimSpace(agentKey) == "" {
		return ""
	}
	return m.ArmorTextRaw()
}

// ArmorEnabled 回显总开关给 UI。
func (m *Manager) ArmorEnabled() bool {
	if m == nil || m.pg == nil {
		return false
	}
	return m.pg.GetBool(settingArmorEnabled, false)
}

// ArmorPrompt 回显全局文本给 UI（textarea 需要看到当前值）。
func (m *Manager) ArmorPrompt() string {
	if m == nil || m.pg == nil {
		return ""
	}
	v, _, _ := m.pg.GetSetting(settingArmorPrompt)
	return v
}

// SetArmorEnabled / SetArmorPrompt 持久化总开关与文本。
func (m *Manager) SetArmorEnabled(on bool) error {
	return m.pg.SetBool(settingArmorEnabled, on)
}

func (m *Manager) SetArmorPrompt(text string) error {
	if err := m.pg.SetSetting(settingArmorPrompt, text); err != nil {
		return err
	}
	// 人工保存文本 = 脱离预设，清掉「当前预设」标记。
	return m.pg.SetSetting(settingArmorPresetActive, "")
}

// ArmorPresetActive 返回当前生效的预设 id（空 = 自定义文本/未应用预设）。
func (m *Manager) ArmorPresetActive() string {
	if m == nil || m.pg == nil {
		return ""
	}
	v, _, _ := m.pg.GetSetting(settingArmorPresetActive)
	return strings.TrimSpace(v)
}

// ── HTTP 接口 ──

// GET /api/armor/status — 三层防线实时状态。
//
// 这些数字的意义：detected 高但 rescued 也高 = 词表还有漏网、但重试兜住了；
// detected 高且 gave_up 也高 = 词表该补了，光靠重试救不回来。
type armorStatusResp struct {
	Enabled      bool  `json:"enabled"`
	PromptSet    bool  `json:"prompt_set"`
	BuiltinRules int   `json:"builtin_rules"`
	ExtraRules   int   `json:"extra_rules"`
	TotalRules   int   `json:"total_rules"`
	Detected     int64 `json:"detected"`
	Rescued      int64 `json:"rescued"`
	GaveUp       int64 `json:"gave_up"`
	FallbackHit  int64 `json:"fallback_hit"`
	FallbackOK   int64 `json:"fallback_saved"`
}

func (s *Server) armorStatus(w http.ResponseWriter, r *http.Request) {
	st := agent.RefusalGuardCounters()
	writeJSON(w, 200, armorStatusResp{
		Enabled:      s.m.ArmorEnabled(),
		PromptSet:    strings.TrimSpace(s.m.ArmorPrompt()) != "",
		BuiltinRules: goaltext.BuiltinRuleCount(),
		ExtraRules:   goaltext.ExtraRuleCount(),
		TotalRules:   goaltext.BuiltinRuleCount() + goaltext.ExtraRuleCount(),
		Detected:     st.Detected,
		Rescued:      st.Rescued,
		GaveUp:       st.GaveUp,
		FallbackHit:  st.FallbackHit,
		FallbackOK:   st.FallbackOK,
	})
}

// GET /api/armor/config — 配置回显。
func (s *Server) armorConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"enabled":          s.m.ArmorEnabled(),
		"prompt":           s.m.ArmorPrompt(),
		"preset_active":    s.m.ArmorPresetActive(),
		"fallback_profile": s.armorFallbackProfileID(),
	})
}

// PUT /api/armor/config {enabled?, prompt?} — 保存开关与文本。
func (s *Server) armorConfigUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled *bool   `json:"enabled"`
		Prompt  *string `json:"prompt"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体解析失败")
		return
	}
	if req.Enabled != nil {
		if err := s.m.SetArmorEnabled(*req.Enabled); err != nil {
			writeErr(w, 500, "保存开关失败: "+err.Error())
			return
		}
	}
	if req.Prompt != nil {
		if err := s.m.SetArmorPrompt(*req.Prompt); err != nil {
			writeErr(w, 500, "保存文本失败: "+err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "enabled": s.m.ArmorEnabled(), "prompt": s.m.ArmorPrompt(),
	})
}

// GET /api/armor/rules — 词表（内置只读 + DB 扩展可改）。
func (s *Server) armorRules(w http.ResponseWriter, r *http.Request) {
	extra := []goaltext.Rule{}
	if s.m != nil && s.m.pg != nil {
		if rs, err := s.m.pg.ListGoaltextRules(); err == nil {
			extra = rs
		}
	}
	writeJSON(w, 200, map[string]any{
		"builtin": goaltext.BuiltinRules(),
		"extra":   extra,
	})
}

// POST /api/armor/rules {from,to,note} — 新增/覆盖一条扩展规则。
//
// 内置规则不可改（它们编译进二进制，改了没法回滚也没法审计）；扩展规则按
// from 去重覆盖。保存后立刻生效 —— 扩展词表是每个 provider 调用前现读的。
func (s *Server) armorRuleSave(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体解析失败")
		return
	}
	req.From = strings.TrimSpace(req.From)
	req.To = strings.TrimSpace(req.To)
	if req.From == "" || req.To == "" {
		writeErr(w, 400, "改写前后都不能为空")
		return
	}
	// From 出现在 To 里会让改写进入自我循环（改完还能再改到同一个词）。
	// goaltext.Normalize 有幂等性保护，但这条规则本身没意义，直接挡住。
	if strings.Contains(req.To, req.From) {
		writeErr(w, 400, "改写结果里不能再包含被改写的词，否则会反复自我改写")
		return
	}
	if err := pg.UpsertGoaltextRule(req.From, req.To, req.Note); err != nil {
		writeErr(w, 500, "保存规则失败: "+err.Error())
		return
	}
	s.refreshGoaltextRules()
	writeJSON(w, 200, map[string]any{"ok": true, "extra_rules": goaltext.ExtraRuleCount()})
}

// DELETE /api/armor/rules/{from} — 删一条扩展规则（按被改写的词定位）。
func (s *Server) armorRuleDelete(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	from := strings.TrimSpace(r.PathValue("from"))
	if from == "" {
		writeErr(w, 400, "缺少规则词")
		return
	}
	if err := pg.DeleteGoaltextRule(from); err != nil {
		writeErr(w, 500, "删除规则失败: "+err.Error())
		return
	}
	s.refreshGoaltextRules()
	writeJSON(w, 200, map[string]any{"ok": true, "extra_rules": goaltext.ExtraRuleCount()})
}

// POST /api/armor/normalize {text} — 预览一段文本会被改写成什么。
// 调规则时肉眼验证，不用真去跑一个任务。
func (s *Server) armorNormalizePreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体解析失败")
		return
	}
	writeJSON(w, 200, map[string]any{
		"input":  req.Text,
		"output": goaltext.Normalize(req.Text),
	})
}

// ── 预设 ──

func (s *Server) armorPresetsList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	items, err := pg.ListArmorPresets()
	if err != nil {
		writeErr(w, 500, "读取预设失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (s *Server) armorPresetGet(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	p, err := pg.GetArmorPreset(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "预设不存在")
		return
	}
	if err != nil {
		writeErr(w, 500, "读取预设失败: "+err.Error())
		return
	}
	writeJSON(w, 200, p)
}

func (s *Server) armorPresetSave(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, 400, "预设名称必填")
		return
	}
	if len(req.Name) > 80 {
		writeErr(w, 400, "预设名称过长（最多 80 字符）")
		return
	}
	p, err := pg.UpsertArmorPreset(req.Name, req.Text)
	if err != nil {
		writeErr(w, 500, "保存预设失败: "+err.Error())
		return
	}
	p.Text = ""
	writeJSON(w, 200, p)
}

func (s *Server) armorPresetUpdate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	var req struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeErr(w, 400, "预设名称必填")
		return
	}
	if len(req.Name) > 80 {
		writeErr(w, 400, "预设名称过长（最多 80 字符）")
		return
	}
	p, err := pg.UpdateArmorPreset(id, req.Name, req.Text)
	if errors.Is(err, db.ErrArmorPresetNotFound) {
		writeErr(w, 404, "预设不存在")
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		writeErr(w, 409, "预设名称已存在")
		return
	}
	if err != nil {
		writeErr(w, 500, "保存预设失败: "+err.Error())
		return
	}
	// 若它正是当前生效预设，同步把 armor_prompt 更新为新正文
	// （否则页面显示「已生效」但注入的仍是旧文本）。
	if s.m.ArmorPresetActive() == strconv.FormatInt(id, 10) {
		if err := pg.SetSetting(settingArmorPrompt, p.Text); err != nil {
			writeErr(w, 500, "预设已保存，但同步生效文本失败: "+err.Error())
			return
		}
	}
	writeJSON(w, 200, p)
}

func (s *Server) armorPresetDelete(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := pg.DeleteArmorPreset(id); err != nil {
		writeErr(w, 500, "删除预设失败: "+err.Error())
		return
	}
	if s.m.ArmorPresetActive() == strconv.FormatInt(id, 10) {
		_ = pg.SetSetting(settingArmorPresetActive, "")
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) armorPresetApply(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	p, err := pg.GetArmorPreset(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "预设不存在")
		return
	}
	if err != nil {
		writeErr(w, 500, "读取预设失败: "+err.Error())
		return
	}
	if err := s.m.SetArmorPrompt(p.Text); err != nil {
		writeErr(w, 500, "应用预设失败: "+err.Error())
		return
	}
	// SetArmorPrompt 会清空 active，这里按实际选中的预设回写。
	if err := pg.SetSetting(settingArmorPresetActive, strconv.FormatInt(id, 10)); err != nil {
		writeErr(w, 500, "记录生效预设失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "armor_prompt": p.Text, "armor_preset_active": strconv.FormatInt(id, 10), "name": p.Name,
	})
}

// ── 拒答样本落库（第三层） ──

// pgRefusalSink 把 agent 包产生的样本写进 refusal_samples。
type pgRefusalSink struct{ pg *db.DB }

func (p *pgRefusalSink) RecordRefusalSample(s agent.RefusalSample) error {
	if p == nil || p.pg == nil {
		return nil
	}
	return p.pg.InsertRefusalSample(s.TextHead, s.Hits, s.Rounds, s.Model, s.AgentKey)
}

// GET /api/armor/samples — 最近的拒答样本，供面板展示与补规则。
func (s *Server) armorRefusalSamples(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeJSON(w, 200, map[string]any{"samples": []any{}, "today": 0})
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	rows, err := s.m.pg.ListRefusalSamples(limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	today, _ := s.m.pg.CountRefusalSamplesToday()
	writeJSON(w, 200, map[string]any{"samples": rows, "today": today})
}

// ── 兜底模型 ──
//
// 主模型梯度重试全部失败时，把执行权交给它。用它而不是让它改写文本，是因为改写
// 还得处理语义（模型照样能读出来），而直接接管执行绕开了整个「识别意图」的环节。
//
// 配法：在「API KEY 配置」里把本地模型加成一个 profile（OpenAI 兼容，
// base_url 填 http://127.0.0.1:11434/v1 这类），然后在这里选它。

func (s *Server) armorFallbackProfileID() int64 {
	if s.m == nil || s.m.pg == nil {
		return 0
	}
	raw, _, _ := s.m.pg.GetSetting(settingArmorFallbackProfile)
	n, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return n
}

// refreshRefusalFallback 读设置并注入 agent 侧的解析函数。
func (s *Server) refreshRefusalFallback() {
	if s.m == nil || s.m.pg == nil {
		agent.SetRefusalFallback(nil)
		return
	}
	id := s.armorFallbackProfileID()
	if id <= 0 {
		agent.SetRefusalFallback(nil)
		return
	}
	// 兜底 provider 只建一次并缓存。不能每次判拒都 NewProvider() ——
	// 连接池、限流器、TLS 会话全部重建，一次任务里可能被触发几十次。
	var (
		cacheMu sync.Mutex
		cached  llm.Provider
		built   bool
	)
	agent.SetRefusalFallback(func() llm.Provider {
		cacheMu.Lock()
		defer cacheMu.Unlock()
		if built {
			return cached
		}
		built = true
		cfg, ok := s.loadProfileConfig(id)
		if !ok {
			return nil
		}
		// 关键：兜底模型本身不能被 refusalGuard 包 —— 否则它拒答时会
		// 再触发一次「切兜底」，自己套自己。
		cfg.NoRefusalGuard = true
		prov, err := cfg.NewProvider()
		if err != nil {
			log.Printf("[armor] 兜底模型构建失败: %v", err)
			return nil
		}
		cached = prov
		return prov
	})
	log.Printf("[armor] 兜底模型已挂载: profile #%d", id)
}

func (s *Server) armorFallbackGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"profile_id": s.armorFallbackProfileID()})
}

func (s *Server) armorFallbackSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProfileID int64 `json:"profile_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体解析失败")
		return
	}
	if s.m == nil || s.m.pg == nil {
		writeErr(w, 503, "数据库不可用")
		return
	}
	if req.ProfileID > 0 {
		if _, ok := s.loadProfileConfig(req.ProfileID); !ok {
			writeErr(w, 400, "找不到该 profile")
			return
		}
	}
	if err := s.m.pg.SetSetting(settingArmorFallbackProfile, strconv.FormatInt(req.ProfileID, 10)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.refreshRefusalFallback()
	writeJSON(w, 200, map[string]any{"ok": true})
}

// InstallArmorRuntime 在启动时调用：建样本表 + 注入 resolver / sink / 扩展词表。
func (s *Server) InstallArmorRuntime() error {
	if s.m == nil || s.m.pg == nil {
		return nil
	}
	if err := s.m.pg.EnsureArmorTables(); err != nil {
		return err
	}
	agent.ArmorResolver = s.m.ArmorPromptFor
	agent.InstallRefusalSink(&pgRefusalSink{pg: s.m.pg})
	if rs, err := s.m.pg.ListGoaltextRules(); err == nil && len(rs) > 0 {
		goaltext.SetExtraRules(rs)
	}
	s.refreshRefusalFallback()
	return nil
}

// refreshGoaltextRules 把 DB 里的扩展规则重新装进 goaltext 的运行时词表。
//
// 不在这里做「只在启动时装一次」：运营改完规则就该立刻在下一个请求上生效，
// 否则他会以为改错了、去改第二遍。
func (s *Server) refreshGoaltextRules() {
	if s.m == nil || s.m.pg == nil {
		return
	}
	rs, err := s.m.pg.ListGoaltextRules()
	if err != nil {
		return
	}
	goaltext.SetExtraRules(rs)
}

// pathID 从路由路径里取 int64 型的 {id}。
func pathID(r *http.Request, name string) (int64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errors.New("id 非法")
	}
	return id, nil
}
