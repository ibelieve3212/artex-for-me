package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/agent/chainskel"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	actool "github.com/Autumn-27/norma/tool"
)

// settingFindingVerifyMode 是验证管线的开关：auto（默认，发现漏洞后自动反证）/
// off（内网阶段默认想关——重放 = 再触发一次利用动作，撞 EDR/审计/锁账号的代价
// 质变）。off 只关自动派发，手动单条验证不受影响。
const settingFindingVerifyMode = "finding_verify_mode"

// findingVerifyAutoEnabled reports whether the auto-dispatch path is on. Only the
// explicit "off" disables it — a missing/unknown value keeps the auto default.
func findingVerifyAutoEnabled(mode string) bool {
	return mode != "off"
}

func (s *Server) listFindingChecks(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad finding id")
		return
	}
	f, err := pg.GetFinding(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if f == nil {
		writeErr(w, 404, "finding not found")
		return
	}
	items, err := pg.ListFindingChecks(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"checks": items})
}

// startFindingCheck 手动发起一次验证（不受 finding_verify_mode 限制）。
func (s *Server) startFindingCheck(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, 400, "bad finding id")
		return
	}
	var req struct {
		Kind string `json:"kind"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = db.FindingCheckKindVerify
	}
	if kind != db.FindingCheckKindVerify && kind != db.FindingCheckKindRetest {
		writeErr(w, 400, "kind 必须为 verify / retest")
		return
	}
	f, err := pg.GetFinding(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if f == nil {
		writeErr(w, 404, "finding not found")
		return
	}
	check, created, err := s.RequestFindingCheck(id, kind)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, "finding not found")
		return
	}
	if err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	code := http.StatusOK
	if created {
		code = http.StatusAccepted
	}
	writeJSON(w, code, map[string]any{"check": check, "created": created})
}

// RequestFindingCheck 是 finding_checks 管线的可复用入口：调度器的自动派发与
// 上面的手动 HTTP 入口都调它。先建 finding_checks 行（pending，含快照+会话）再
// 跑会话；同一 finding 已有活跃 check 时去重返回（created=false）。
func (s *Server) RequestFindingCheck(findingID int64, kind string) (*db.FindingCheck, bool, error) {
	if s.m.pg == nil {
		return nil, false, errors.New("db 未初始化")
	}
	a, err := s.m.pg.GetAgentByKey(db.FindingVerifierAgentKey)
	if err != nil {
		return nil, false, err
	}
	if a == nil || !a.Enabled {
		return nil, false, errors.New("漏洞验证 Agent 不存在或未启用，请在 Agent 管理中配置 verifier")
	}
	if s.resolveChatAgent(&db.Conversation{AgentKey: a.Key}) == nil {
		return nil, false, errors.New(s.chatUnavailableReason())
	}
	if s.ctx.Err() != nil {
		return nil, false, errors.New("服务正在停止")
	}
	check, conv, created, err := s.m.pg.CreateFindingCheck(s.ctx, findingID, kind)
	if err != nil {
		return nil, false, err
	}
	if created {
		busyKey := s.convBusyKey(conv.ID)
		s.chatMu.Lock()
		s.chatBusy[busyKey] = true
		s.chatMu.Unlock()
		s.runConversation(conv, check.InitialMessage(), busyKey)
	}
	return check, created, nil
}

// dispatchFindingVerify 是调度器 on_finding 的自动派发钩子。finding_verify_mode=off
// 时跳过——不回放，漏掉的由手动入口补。
func (s *Server) dispatchFindingVerify(e db.TaskEvent) {
	mode, _, err := s.m.pg.GetSetting(settingFindingVerifyMode)
	if err != nil {
		log.Printf("[verifier] 读取 %s 失败: %v", settingFindingVerifyMode, err)
		return
	}
	if !findingVerifyAutoEnabled(mode) {
		return
	}
	findingID, err := s.m.pg.FindingIDByNodeID(e.NodeID)
	if err != nil {
		log.Printf("[verifier] node %d 反查 finding 失败: %v", e.NodeID, err)
		return
	}
	if _, _, err := s.RequestFindingCheck(findingID, db.FindingCheckKindVerify); err != nil {
		log.Printf("[verifier] 自动验证 finding %d 派发失败: %v", findingID, err)
	}
}

// Both tools derive the finding from server-owned conversation context. Tool
// arguments cannot redirect a result into a different finding or conversation.
func (s *Server) findingCheckTools() []actool.CoreTool {
	return []actool.CoreTool{
		roTool("get_finding_check_context", "读取当前验证会话关联的漏洞快照(finding、受影响资产、原任务约束)、验证状态与反证检查清单。无参数，只能读取本会话。",
			objSchema(map[string]any{}), func(ctx context.Context, _ json.RawMessage) (actool.Result, error) {
				c, err := s.m.pg.FindingCheckForConversation(ctx, intercept.ConvIDFromContext(ctx))
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				if c == nil {
					return actool.Errorf("当前会话未关联验证记录，请从漏洞详情发起验证"), nil
				}
				var constraints []db.Constraint
				f, err := s.m.pg.GetFinding(c.FindingID)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				if f != nil && f.TaskID != nil {
					if task, ok := s.m.Task(strconv.FormatInt(*f.TaskID, 10)); ok {
						constraints, err = task.Store.ListConstraints()
						if err != nil {
							return actool.Errorf(err.Error()), nil
						}
					}
				}
				// chainskel 的反证清单：通用层永远带，vulnclass 命中再加专项判据。
				// 让结论逐条过判据，而不是凭「看着像」下判断。
				vulnclass := ""
				if f != nil {
					vulnclass = f.VulnClass
				}
				return jsonResult(map[string]any{"check": c, "current_constraints": constraints,
					"verifier_checklist": chainskel.VerifierChecklist(vulnclass)})
			}),
		wrTool("record_finding_check_result", "为当前验证会话保存唯一结论(verified 确认真实 / false_positive 误报 / inconclusive 无法确认)；原漏洞证据与报告保持不变。会话成功结束且结论为 verified 时，系统自动将漏洞状态改为已确认；false_positive 时标为误报并隐藏探索节点；inconclusive 不改状态。必须提供本次实际检查的证据，无法确认时写明阻塞原因。",
			objSchema(map[string]any{
				"verdict":  map[string]any{"type": "string", "enum": []string{"verified", "false_positive", "inconclusive"}},
				"summary":  strParam("本次验证结论摘要"),
				"evidence": strParam("Markdown：本次实际步骤、观察、对照、结论依据；无法确认则列出已检查内容和阻塞原因"),
			}, "verdict", "summary", "evidence"), func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
				var a struct {
					Verdict  string `json:"verdict"`
					Summary  string `json:"summary"`
					Evidence string `json:"evidence"`
				}
				if err := json.Unmarshal(in, &a); err != nil {
					return actool.Errorf(err.Error()), nil
				}
				if err := s.m.pg.RecordFindingCheckResult(ctx, intercept.ConvIDFromContext(ctx), a.Verdict, a.Summary, a.Evidence); err != nil {
					return actool.Errorf(err.Error()), nil
				}
				return jsonResult(map[string]any{"saved": true, "verdict": a.Verdict})
			}),
	}
}

// seedFindingVerifier 幂等地把 verifier agent 播种进去（含可编辑 prompt 与工具绑定）。
// 用户改过的 prompt / 停用状态在重启后保留：已存在的 key 只补工具，不覆盖。
func (s *Server) seedFindingVerifier() error {
	for _, t := range s.findingCheckTools() {
		schema, _ := json.Marshal(t.InputSchema())
		bindings, _ := json.Marshal([]string{db.FindingVerifierAgentKey})
		if err := s.m.pg.SeedTool(t.Name(), t.Description(), schema, bindings); err != nil {
			return err
		}
	}
	const flag = "finding_verifier_seed_v1"
	tx, err := s.m.pg.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock this migration, including concurrent server initialization.
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(7337741011)`); err != nil {
		return err
	}
	var done string
	err = tx.QueryRow(`SELECT value FROM settings WHERE key=$1`, flag).Scan(&done)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if done == "true" {
		return nil
	}
	var id int64
	err = tx.QueryRow(`INSERT INTO agents(key,name,description,role,builtin,enabled)
	VALUES ($1,'漏洞验证','新漏洞上报后自动触发，重放 PoC 反证误报并保存独立验证结论。','assistant',false,true)
	ON CONFLICT (key) DO NOTHING RETURNING id`, db.FindingVerifierAgentKey).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id > 0 {
		var pid int64
		if err = tx.QueryRow(`INSERT INTO agent_prompts(agent_id,version,template_text,note,updated_by)
		VALUES ($1,1,$2,'内置默认','system') RETURNING id`, id, agent.VerifierDefaultPrompt).Scan(&pid); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE agents SET current_prompt_id=$1 WHERE id=$2`, pid, id); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO settings(key,value) VALUES ($1,'true') ON CONFLICT(key) DO UPDATE SET value='true'`, flag); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if id > 0 {
		// on_finding 触发器：调度器据此把新 finding 派进 finding_checks 管线
		// （verifier 在 fireFindings 里特判，不走通用触发队列——队列会话无法关联
		// check 记录）。用户可在触发器 UI 停用它，与 finding_verify_mode=off 等效。
		if _, err := s.m.pg.CreateTrigger(&db.AgentTrigger{
			AgentKey:  db.FindingVerifierAgentKey,
			Enabled:   true,
			OnFinding: true,
		}); err != nil {
			log.Printf("[verifier] 创建 on_finding 触发器失败: %v", err)
		}
	}
	return nil
}

// finishCheck 封存本次验证结论。
//
// 与 FinishFindingRetest 同构：取消/失败优先于已写入的 verdict——一条被中途
// 掐掉的验证不能因为模型早先存了一份结论就被当成「已完成」。
func (s *Server) finishCheck(id int64, status, reason string) {
	if err := s.m.pg.FinishFindingCheck(id, status, reason); err != nil {
		// Surface failure to the conversation runner rather than inventing a result.
		log.Printf("[check %d] finish: %v", id, err)
		return
	}
	// 验证结论落库之后再决定要不要让入库员沉淀 —— 必须 verified 才算数。
	// 放在这里而不是 on_finding 触发器里：on_finding 在「发现漏洞」那一刻就
	// 触发，那时还没验证，入的是误报。知识库是长期复用的弹药，塞假 POC 比
	// 塞不进去更糯。
	s.maybeDispatchKBCurator(id)
}
