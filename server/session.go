// session.go 装配立足点会话子系统（内网渗透期 1a,INTRANET-PIVOT-DESIGN.md §4.2):
// 进程内 Registry + DB 恢复 + 四个 host 工具（register_session/session_exec/
// session_read/session_write)。工具全部是普通工具调用——自动过 guard 审批、
// 自动进 activity 留痕，这是相对外部通道的本质优势。
//
// 立足点策略（foothold ladder):webshell 优先为主通道；反弹/隧道后期经主通道投递。
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/session"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// maxSessionToolOutput 是 session_exec/session_read 返回给模型的输出上限（64KB)。
const maxSessionToolOutput = 64 * 1024

// 启动探活参数（治理假存活：靶场已停、台账仍显示 alive):只探 last_beat 超过
// sessionStaleProbeAge 的 alive 会话（新鲜会话近期刚用过，不必再探）;每会话
// startupProbePerTimeout 超时，最多 startupProbeMaxConc 并发，整体预算
// startupProbeBudget。阈值改动只动 sessionStaleProbeAge 这一个常量。
const (
	sessionStaleProbeAge   = 24 * time.Hour
	startupProbePerTimeout = 8 * time.Second
	startupProbeBudget     = 60 * time.Second
	startupProbeMaxConc    = 8
)

// sessionNeedsStartupProbe 是启动探活的阈值判定（纯函数，可测）:
// alive 且 last_beat 距今超过 age 才需要探活；恰好在边界上不算陈旧。
func sessionNeedsStartupProbe(rec *db.SessionRecord, now time.Time, age time.Duration) bool {
	return rec != nil && rec.Status == db.SessionAlive && now.Sub(rec.LastBeat) > age
}

// initSessions 建会话注册表与落库访问层，并从 DB 恢复存活会话
// (restore_reverse_listeners 模式：启动重建驱动，不逐条重探马型）。恢复后对
// 陈旧（last_beat 超 sessionStaleProbeAge）会话做一次异步启动探活
// (startupProbeStale)：失败诚实标 dead，治理假存活；新鲜会话仍由下次使用时的
// 真实请求验证。失败只记日志，不拖垮启动。
func (s *Server) initSessions() {
	if s.m.pg == nil {
		return
	}
	s.sessStore = db.NewSessionStore(s.m.pg, s.jwtKey)
	s.sessReg = session.NewRegistry()
	recs, err := s.sessStore.List(s.ctx, db.SessionAlive)
	if err != nil {
		log.Printf("[session] 启动恢复读取失败: %v", err)
		return
	}
	restored := 0
	for _, rec := range recs {
		var sec session.Secret
		if err := json.Unmarshal(rec.Secret, &sec); err != nil {
			log.Printf("[session] 会话 %d secret 解析失败，跳过: %v", rec.ID, err)
			continue
		}
		var sh *session.HTTPShell
		switch rec.Kind {
		case "http_php", "http_phpcmd", "http_jsp", "http_aspx", "http_phpenc", "http_jspenc":
			sh, err = session.RestoreHTTPShell(rec.ID, sec)
		case "reverse":
			// 期 5:reverse 会话活在 penelope 进程内存,MCP 接入参数随平台进程
			// 丢失,不可恢复——initReverse 已统一诚实标 dead,这里静默跳过。
			continue
		default:
			log.Printf("[session] 会话 %d 类型 %s 本期不支持恢复，跳过", rec.ID, rec.Kind)
			continue
		}
		if err != nil {
			log.Printf("[session] 会话 %d 恢复失败，跳过: %v", rec.ID, err)
			continue
		}
		s.sessReg.Add(sh)
		restored++
	}
	if len(recs) > 0 {
		log.Printf("[session] 启动恢复：%d/%d 条存活会话已载入注册表", restored, len(recs))
	}
	// 启动卫生：对陈旧（last_beat 超 24h)alive 会话异步探活，失败诚实标 dead。
	// 异步执行不拖启动；整体预算 60s 内完成。
	go s.startupProbeStale(recs)
}

// startupProbeStale 对陈旧 alive 会话并发探活：成功刷新 last_beat（状态归
// alive),失败诚实标 dead。只探注册表内会话（reverse/恢复失败的行无驱动可探，
// 维持现状）。结束后日志汇报「启动探活：N 活 M 死」。
func (s *Server) startupProbeStale(recs []*db.SessionRecord) {
	ctx, cancel := context.WithTimeout(s.ctx, startupProbeBudget)
	defer cancel()
	sem := make(chan struct{}, startupProbeMaxConc)
	var wg sync.WaitGroup
	var aliveN, deadN atomic.Int64
	probed := 0
	now := time.Now()
	for _, rec := range recs {
		if !sessionNeedsStartupProbe(rec, now, sessionStaleProbeAge) {
			continue
		}
		sess, ok := s.sessReg.Get(rec.ID)
		if !ok {
			continue
		}
		probed++
		wg.Add(1)
		go func(id int64, sess session.Session) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			pctx, pcancel := context.WithTimeout(ctx, startupProbePerTimeout)
			err := sess.Test(pctx)
			pcancel()
			// 状态落库用独立短 ctx：探活 ctx 可能已随预算/超时取消，标死必须落库。
			dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer dcancel()
			if err != nil {
				if uerr := s.sessStore.UpdateStatus(dctx, id, db.SessionDead); uerr != nil {
					log.Printf("[session] 启动探活：会话 %d 标 dead 落库失败： %v", id, uerr)
				}
				deadN.Add(1)
				return
			}
			_ = s.sessStore.UpdateStatus(dctx, id, db.SessionAlive)
			s.sessStore.Touch(dctx, id)
			aliveN.Add(1)
		}(rec.ID, sess)
	}
	wg.Wait()
	if probed > 0 {
		log.Printf("[session] 启动探活：%d 活 %d 死（共探 %d 条陈旧会话）",
			aliveN.Load(), deadN.Load(), probed)
	}
}

// sessionRoECheck 在登记会话前校验目标 URL 的 host 是否在本任务 RoE 范围内：
// strict 拦截、warn 告警放行、范围未登记/范围内直接放行。返回告警文本（可空）
// 与拦截错误（可空）。非任务运行（无 task scope 可查）按未登记范围放行。
func (s *Server) sessionRoECheck(ctx context.Context, rawURL string) (string, error) {
	ri := agent.RunInfoFrom(ctx)
	if ri.TaskID <= 0 || s.m.pg == nil {
		return "", nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", nil // 提取不出目标 = 无目标,不拦截（与 guard RoE 保守取向一致）
	}
	mode, _, _ := s.m.pg.GetSetting(settingRoEEnforcement)
	if strings.EqualFold(strings.TrimSpace(mode), "off") {
		return "", nil
	}
	rows, err := s.m.pg.Assets().ListTaskScope(ri.TaskID)
	if err != nil {
		return "", nil // 读取失败按未登记范围处理（fail-open,与 guard 一致）
	}
	verdict := guard.NewScopeMatcher(scopeRulesFromRows(rows)).Check(u.Hostname())
	if verdict != guard.ScopeOut {
		return "", nil
	}
	msg := fmt.Sprintf("RoE 授权范围检查：webshell 目标 %s 不在本任务(task %d)已登记范围内。"+
		"如需放行：把目标加入任务范围(add_task_scope)，或在系统设置把 roe_enforcement 改为 warn/off。",
		u.Hostname(), ri.TaskID)
	if strings.EqualFold(strings.TrimSpace(mode), "strict") {
		return "", fmt.Errorf("%s", msg)
	}
	return "⚠ " + msg, nil // warn：告警放行
}

// --- host 工具（默认绑 worker;seed 进 tools 表，按 agent 过滤） ---

func sessionPerm(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

// sessionTools 返回立足点工具(期 1a 四个 + 加密马生成 + 期 2 被动侦察)。sessReg 为 nil
// (DB 未就绪)时不提供。
func (s *Server) sessionTools() []actool.CoreTool {
	if s.sessReg == nil || s.sessStore == nil {
		return nil
	}
	return []actool.CoreTool{
		s.listSessionsTool(),
		s.registerSessionTool(),
		s.sessionExecTool(),
		s.sessionReadTool(),
		s.sessionWriteTool(),
		s.generateWebshellTool(), // 自研加密马生成(phpenc/jspenc)
		s.sessionReconTool(),     // 期 2 被动侦察(只读命令包 + recon 解析)
		s.sessionEvalTool(),      // PHP 代码执行（safe_mode 目标的替代通道）
	}
}

// listSessionsTool 让 agent 发现当前任务可用的立足点会话。没有它，只有亲手
// register_session 过的 worker 知道 session_id；其它 worker/mainagent 就算拿到
// session_exec 也无从下手（实测：近 2 天 session_exec/session_recon 调用数为 0）。
func (s *Server) listSessionsTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "list_sessions",
		Description: "列出当前任务可用的立足点会话（WebShell / 反弹会话），返回 session_id、URL、马型、状态、最后成功时间、所属任务。" +
			"调用 session_exec / session_read / session_write / session_recon 前先用它确认 session_id；" +
			"默认同时包含本任务登记的会话和未关联任务的人工会话（include_global=true）。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"include_global": map[string]any{"type": "boolean", "description": "是否包含未关联任务的人工会话（默认 true）"},
				"status":         strParam("可选：只列 alive 或 dead（默认全部）"),
			},
		},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				IncludeGlobal *bool  `json:"include_global"`
				Status        string `json:"status"`
			}
			_ = json.Unmarshal(in, &a)
			includeGlobal := true
			if a.IncludeGlobal != nil {
				includeGlobal = *a.IncludeGlobal
			}
			status := strings.ToLower(strings.TrimSpace(a.Status))
			ri := agent.RunInfoFrom(ctx)
			recs, err := s.sessStore.List(ctx, "")
			if err != nil {
				return actool.Errorf(fmt.Sprintf("会话台账读取失败: %v", err)), nil
			}
			items := make([]map[string]any, 0, len(recs))
			for _, rec := range recs {
				if ri.TaskID > 0 {
					// 任务内默认只看本任务 + 全局人工会话；其它任务的会话不串台。
					if rec.CreatedByTask != ri.TaskID && !(includeGlobal && rec.CreatedByTask == 0) {
						continue
					}
				}
				if (status == db.SessionAlive || status == db.SessionDead) && rec.Status != status {
					continue
				}
				platform := ""
				var sec session.Secret
				if json.Unmarshal(rec.Secret, &sec) == nil {
					platform = sec.Platform
				}
				items = append(items, map[string]any{
					"session_id": rec.ID, "kind": rec.Kind, "lang": rec.Lang,
					"url": rec.URL, "platform": platform, "status": rec.Status,
					"created_by_task": rec.CreatedByTask, "last_beat": rec.LastBeat,
					"name": rec.Name,
				})
			}
			// alive 优先，同状态按最后心跳倒序（最近能用的排前面）。
			sort.SliceStable(items, func(i, j int) bool {
				ai := items[i]["status"] == db.SessionAlive
				aj := items[j]["status"] == db.SessionAlive
				if ai != aj {
					return ai
				}
				ti, _ := items[i]["last_beat"].(time.Time)
				tj, _ := items[j]["last_beat"].(time.Time)
				return ti.After(tj)
			})
			return jsonResult(map[string]any{"sessions": items, "count": len(items)})
		},
	})
}

// sessionEvalTool 在 PHP 马上直接 eval PHP 代码，绕过 shell。用于 safe_mode /
// safe_mode_exec_dir 目标：session_exec 的 shell 命令被拦，但 PHP 函数仍可用。
func (s *Server) sessionEvalTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "session_eval",
		Description: "在已登记的 PHP 马（lang=php / phpxor）上直接执行 PHP 代码（走马本身的 eval，不经过 shell）。" +
			"用于 safe_mode / disable_functions 目标：session_exec 被禁时仍可读文件、查 PHP 版本/配置、列目录、读数据库配置。" +
			"code 里不要带 <?php / ?>；用 echo/print 输出，返回捕获到的 stdout。非 PHP 会话请用 session_exec。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{"type": "integer", "description": "会话 id（list_sessions / register_session 返回）"},
				"code":       strParam("要执行的 PHP 代码（不带 <?php / ?>；用 echo 输出）"),
				"timeout":    map[string]any{"type": "integer", "description": "超时秒数（可选，默认 15）"},
			},
			"required": []any{"session_id", "code"},
		},
		ReadOnly:    func(json.RawMessage) bool { return false },
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				SessionID int64  `json:"session_id"`
				Code      string `json:"code"`
				Timeout   int    `json:"timeout"`
			}
			_ = json.Unmarshal(in, &a)
			if strings.TrimSpace(a.Code) == "" {
				return actool.Errorf("code 必填"), nil
			}
			sess, err := s.lookupSession(a.SessionID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			ev, ok := sess.(interface {
				EvalPHP(context.Context, string, time.Duration) (string, error)
			})
			if !ok {
				return actool.Errorf("该会话不支持 PHP eval（不是 php/phpxor 马）；请用 session_exec"), nil
			}
			start := time.Now()
			out, err := ev.EvalPHP(ctx, a.Code, time.Duration(a.Timeout)*time.Second)
			ms := time.Since(start).Milliseconds()
			if err != nil {
				return actool.Errorf("PHP eval 失败: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"session_id": a.SessionID, "stdout": clipOutput(out), "ms": ms,
			})
		},
	})
}

// clipOutput 把工具输出截到 64KB（与 session_exec 同口径），避免把大文件塞进上下文。
func clipOutput(s string) string {
	const max = maxSessionToolOutput
	if len(s) <= max {
		return s
	}
	b := []byte(s)[:max]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b) + "\n…(truncated)"
}

// registerSessionTool 让 worker 把拿到的 webshell 登记为平台管理的立足点会话：
// 先无害探针探测马型，成功才落库登记；失败返回探针回显摘要，不伪造成功。
func (s *Server) registerSessionTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "register_session",
		Description: "【立足点主通道】把已拿到的 webshell 登记为平台管理的会话。" +
			"马型:PHP eval 一句话(php)、PHP 命令执行马(phpcmd:POST 参数直接是 shell 命令、马体直接 exec 回显,无 eval)、jsp / aspx / auto(自动探测,eval 探针与 cmd 探针分开判型);自定义 XOR 裸 body 马(phpxor:body=base64(\"junk|\"+PHP代码 逐字节 XOR KEY[(i+1)&15])，password 传 16 字节密钥);自研加密马(phpenc/jspenc,由 generate_webshell 生成)," +
			"加密马全密文通信、每会话独立密钥,登记时必须传 secret=generate_webshell 返回的 key_b64。" +
			"先向 URL 发无害探针（明文马 echo 哨兵；加密马 op=probe 加密探针）探测马型与可用执行函数，探测成功才登记，" +
			"返回 session_id、马型（eval/cmd/jsp/aspx/enc)、可用执行函数、disable_functions 指纹与内建 LD_PRELOAD 绕过可用性；" +
			"失败返回明确原因（区分马不可达/探针协议不匹配/疑似被拦，附回显摘要，不伪造）。登记时目标 host 会过 RoE 任务范围校验。" +
			"立足点策略：webshell 优先为主通道；后续 session_exec/session_read/session_write 都经它在目标侧执行，注意 OPSEC。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url":      strParam("webshell 完整 URL，含协议（必填）"),
				"password": strParam("连接密码（POST 字段名，默认 cmd；加密马不需要）"),
				"lang":     strParam("马语言：php / phpcmd(PHP 命令执行马,POST 参数直接是 shell 命令) / jsp / aspx / auto（明文马，默认 auto）;phpxor（自定义 XOR 裸 body，password=16 字节密钥）;phpenc / jspenc（自研加密马）"),
				"secret":   strParam("加密马密钥（仅 phpenc/jspenc 必填：generate_webshell 返回的 key_b64)"),
			},
			"required": []any{"url"},
		},
		ReadOnly:    func(json.RawMessage) bool { return false },
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				URL      string `json:"url"`
				Password string `json:"password"`
				Lang     string `json:"lang"`
				Secret   string `json:"secret"`
			}
			_ = json.Unmarshal(in, &a)
			a.URL = strings.TrimSpace(a.URL)
			if a.URL == "" {
				return actool.Errorf("url 为必填参数"), nil
			}
			warn, roeErr := s.sessionRoECheck(ctx, a.URL)
			if roeErr != nil {
				return actool.Errorf(roeErr.Error()), nil
			}
			var sh *session.HTTPShell
			var info session.ProbeInfo
			var err error
			if a.Lang == "phpenc" || a.Lang == "jspenc" {
				// 模型常把加密马密钥本能地放进 password(一句话马的连接密钥语义),
				// secret 为空时接受 password 作为别名,避免可预期的误用循环。
				if strings.TrimSpace(a.Secret) == "" {
					a.Secret = strings.TrimSpace(a.Password)
				}
				if a.Secret == "" {
					return actool.Errorf("加密马(" + a.Lang + "）登记需要密钥：把 generate_webshell 返回的 key_b64 放进 secret(或 password)参数"), nil
				}
				sh, info, err = session.ProbeEnc(ctx, a.URL, a.Lang, a.Secret)
			} else {
				sh, info, err = session.Probe(ctx, a.URL, a.Password, a.Lang)
			}
			if err != nil {
				return actool.Errorf("探测失败：" + err.Error()), nil
			}
			secret, _ := json.Marshal(sh.Secret())
			ri := agent.RunInfoFrom(ctx)
			rec := &db.SessionRecord{
				Kind: info.Kind, URL: a.URL, Secret: secret, Lang: info.Lang,
				Status: db.SessionAlive, CreatedByTask: ri.TaskID, CreatedByIntent: ri.IntentID,
			}
			id, err := s.sessStore.Create(ctx, rec)
			if err != nil {
				return actool.Errorf("会话落库失败：" + err.Error()), nil
			}
			sh.SetID(id)
			s.sessReg.Add(sh)
			// webshell 本身登记为 endpoint 资产（复用 insert_assets 路径）;best-effort。
			var assetID int64
			if s.m.Assets() != nil {
				if aid, aerr := s.m.Assets().UpsertEndpoint(db.UpsertEndpointReq{
					URL: a.URL, Method: "POST", TaskID: ri.TaskID,
				}); aerr == nil {
					assetID = aid
					s.sessStore.SetHostAsset(ctx, id, aid)
				}
			}
			out := map[string]any{
				"session_id": id, "kind": info.Kind, "lang": info.Lang,
				"variant": info.Variant, "funcs": info.Funcs, "platform": info.Platform,
				"shell_type": shellTypeLabel(info), "message": registerMessage(info),
			}
			if assetID > 0 {
				out["host_asset_id"] = assetID
			}
			// disable_functions 指纹与内建绕过可用性（复盘 R1)：如实上报，不伪造。
			if strings.HasPrefix(info.Lang, "php") && info.Variant != "cmd" {
				out["disable_functions"] = info.DisableFunctions
				out["mail"], out["putenv"] = info.Mail, info.Putenv
				if info.Bypass != "" {
					out["bypass"], out["bypass_lib"] = info.Bypass, info.BypassLib
				}
				if info.BypassNote != "" {
					out["bypass_note"] = info.BypassNote
				}
			}
			if len(info.Funcs) == 0 && strings.HasPrefix(info.Lang, "php") && info.Variant != "cmd" {
				if info.Bypass != "" {
					out["warning"] = "目标 PHP 禁用了全部命令执行函数（disable_functions);session_exec 直执行不可用，文件读写仍可用；" +
						"已登记 LD_PRELOAD 绕过（.so 已投递 " + info.BypassLib + "),session_exec 接通绕过执行是后续项"
				} else {
					out["warning"] = "目标 PHP 禁用了全部命令执行函数（disable_functions);session_exec 不可用，文件读写仍可用"
				}
			}
			if warn != "" {
				out["roe_warning"] = warn
			}
			return jsonResult(out)
		},
	})
}

// shellTypeLabel 给模型的人类可读马型标签。
func shellTypeLabel(info session.ProbeInfo) string {
	switch {
	case strings.HasSuffix(info.Lang, "enc"):
		return "enc"
	case info.Lang == "phpcmd" || info.Variant == "cmd":
		return "cmd"
	case info.Lang == "php" || info.Lang == session.LangPHPCustomXOR:
		return "eval"
	default:
		return info.Lang
	}
}

// registerMessage 是登记结论的明示文案（复盘 R1：命令马登记成功必须明示）。
func registerMessage(info session.ProbeInfo) string {
	switch shellTypeLabel(info) {
	case "cmd":
		return "已登记为命令执行马（cmdshell):session_exec 直接透传 shell 命令（哨兵同步），文件读写走 shell base64 通道"
	case "enc":
		return "已登记为加密会话（" + info.Lang + ")：全密文通信"
	case "eval":
		if info.DisableFunctions {
			if info.Bypass != "" {
				return "已登记为 PHP eval 马；disable_functions 全禁，session_exec 直执行不可用，已确认 LD_PRELOAD 绕过可用"
			}
			return "已登记为 PHP eval 马；disable_functions 全禁，session_exec 不可用，仅文件读写"
		}
		return "已登记为 PHP eval 马（" + info.Variant + " 族）"
	default:
		return "已登记为 " + info.Lang + " 会话"
	}
}

// generateWebshellTool 生成自研加密 webshell 马体（phpenc/jspenc):AES-256-GCM
// 全密文通信 + 随机填充（PHP 无 GCM 时马体运行时降级 CBC+HMAC)，每会话独立随机
// 密钥，变量/函数名每份随机化。工具只在平台侧渲染模板，不触碰目标。
func (s *Server) generateWebshellTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "generate_webshell",
		Description: "生成自研加密 webshell 马体（phpenc/jspenc)：请求/响应全密文（AES-256-GCM,PHP 无 GCM 时马体自动降级 CBC+HMAC)、随机填充杀流量签名、" +
			"每会话独立随机密钥、变量名随机化；可选轻度混淆（字符串拆分/拼接，不用 eval(base64) 高特征形态）。" +
			"返回马体内容 content、建议文件名 filename、密钥 key_b64 与密钥摘要。" +
			"用法：把 content 以上述文件名上传到目标（经已有立足点或文件上传漏洞），然后 register_session(lang=phpenc|jspenc, secret=key_b64) 登记为加密会话。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"lang":      strParam("马体语言：php / jsp（必填）"),
				"obfuscate": map[string]any{"type": "boolean", "description": "PHP 马体轻度语法变形（字符串拆分/拼接），默认 false"},
				"note":      strParam("备注（随生成结果返回，便于审计对照，可选）"),
			},
			"required": []any{"lang"},
		},
		ReadOnly:    func(json.RawMessage) bool { return true }, // 只读：平台侧渲染，无外部副作用
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				Lang      string `json:"lang"`
				Obfuscate bool   `json:"obfuscate"`
				Note      string `json:"note"`
			}
			_ = json.Unmarshal(in, &a)
			gen, err := session.GenerateShell(a.Lang, a.Obfuscate, a.Note)
			if err != nil {
				return actool.Errorf("马体生成失败：" + err.Error()), nil
			}
			return jsonResult(gen)
		},
	})
}

// sessionExecTool 经会话在目标侧执行命令（目标侧执行 = 网络位置在立足点）。
func (s *Server) sessionExecTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "session_exec",
		Description: "经已登记的立足点会话在【目标侧】执行一条 shell 命令（立足点主通道，webshell 优先）。" +
			"command 必须是目标系统的 shell 命令（Linux 用 sh/POSIX 语法，Windows 用 cmd 语法），**不是 PHP/Java 代码**；" +
			"要探测 PHP 版本用 `php -v` 或 `php -r 'echo PHP_VERSION;'`（需目标有 php CLI）。" +
			"复杂命令（含引号/换行）自动 base64 后管道给 sh 执行，不依赖可写临时目录；同会话执行串行（防多 worker 输出串台）。" +
			"返回 stdout/stderr;stderr 与 stdout 合并（webshell 通道无法分离）;输出超 64KB 截断标注。" +
			"命令在目标机器上运行，注意 OPSEC（日志/进程/网络留痕）。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{"type": "integer", "description": "register_session 返回的会话 id"},
				"command":    strParam("要在目标侧执行的 shell 命令"),
				"timeout":    map[string]any{"type": "integer", "description": "超时秒数（可选，默认 15)"},
			},
			"required": []any{"session_id", "command"},
		},
		ReadOnly:    func(json.RawMessage) bool { return false },
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				SessionID int64  `json:"session_id"`
				Command   string `json:"command"`
				Timeout   int    `json:"timeout"`
			}
			_ = json.Unmarshal(in, &a)
			// 会话级门控：绑定了某条马的会话只能操作那条马（未绑定会话保持原行为）。
			if gerr := webShellGuard(ctx, a.SessionID); gerr != nil {
				return actool.Errorf(gerr.Error()), nil
			}
			sess, err := s.lookupSession(a.SessionID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			timeout := time.Duration(a.Timeout) * time.Second
			// per-worker 命名空间（复盘 R5)：目标侧临时文件按 task_intent 前缀
			// 注入，多 worker 共用同一会话不再互相覆盖落盘脚本；驱动内
			// per-session 锁保证同会话执行串行，防输出串台。
			ri := agent.RunInfoFrom(ctx)
			execCtx := session.WithTmpPrefix(ctx, session.WorkerTmpPrefix(ri.TaskID, ri.IntentID))
			stdout, stderr, err := sess.Exec(execCtx, a.Command, timeout)
			s.sessStore.Touch(ctx, a.SessionID)
			if err != nil {
				return actool.Errorf("执行失败：" + err.Error()), nil
			}
			out := map[string]any{"stdout": truncateOutput(stdout), "stderr": truncateOutput(stderr)}
			if len(stdout) > maxSessionToolOutput || len(stderr) > maxSessionToolOutput {
				out["truncated"] = true
			}
			return jsonResult(out)
		},
	})
}

// sessionReadTool 经会话读目标侧文件（大文件分块）。
func (s *Server) sessionReadTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "session_read",
		Description: "经立足点会话读取目标侧文件（大文件自动 512KB 分块）。" +
			"文本返回 content（超 64KB 截断标注）;二进制返回 content_base64。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{"type": "integer", "description": "会话 id"},
				"path":       strParam("目标侧文件绝对路径"),
			},
			"required": []any{"session_id", "path"},
		},
		ReadOnly:    func(json.RawMessage) bool { return false },
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				SessionID int64  `json:"session_id"`
				Path      string `json:"path"`
			}
			_ = json.Unmarshal(in, &a)
			// 会话级门控：绑定了某条马的会话只能操作那条马（未绑定会话保持原行为）。
			if gerr := webShellGuard(ctx, a.SessionID); gerr != nil {
				return actool.Errorf(gerr.Error()), nil
			}
			sess, err := s.lookupSession(a.SessionID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			data, err := sess.ReadFile(ctx, strings.TrimSpace(a.Path))
			s.sessStore.Touch(ctx, a.SessionID)
			if err != nil {
				return actool.Errorf("读取失败：" + err.Error()), nil
			}
			out := map[string]any{"size": len(data)}
			truncated := false
			if len(data) > maxSessionToolOutput {
				data = data[:maxSessionToolOutput]
				truncated = true
			}
			if utf8.Valid(data) {
				out["content"] = string(data)
			} else {
				out["content_base64"] = base64.StdEncoding.EncodeToString(data)
			}
			if truncated {
				out["truncated"] = true
			}
			return jsonResult(out)
		},
	})
}

// sessionWriteTool 经会话写目标侧文件（大文件分块 append)。
func (s *Server) sessionWriteTool() actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "session_write",
		Description: "经立足点会话向目标侧写文件（二进制安全，大文件自动 512KB 分块 append)。" +
			"写文件是高危写操作，注意 OPSEC（落盘有被查杀引擎发现的检测面）。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"session_id":     map[string]any{"type": "integer", "description": "会话 id"},
				"path":           strParam("目标侧文件绝对路径"),
				"content":        strParam("文本内容（与 content_base64 二选一）"),
				"content_base64": strParam("二进制内容的 base64（与 content 二选一，优先）"),
			},
			"required": []any{"session_id", "path"},
		},
		ReadOnly:    func(json.RawMessage) bool { return false },
		Permissions: sessionPerm,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				SessionID     int64  `json:"session_id"`
				Path          string `json:"path"`
				Content       string `json:"content"`
				ContentBase64 string `json:"content_base64"`
			}
			_ = json.Unmarshal(in, &a)
			// 会话级门控：绑定了某条马的会话只能操作那条马（未绑定会话保持原行为）。
			if gerr := webShellGuard(ctx, a.SessionID); gerr != nil {
				return actool.Errorf(gerr.Error()), nil
			}
			sess, err := s.lookupSession(a.SessionID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			data := []byte(a.Content)
			if a.ContentBase64 != "" {
				data, err = base64.StdEncoding.DecodeString(a.ContentBase64)
				if err != nil {
					return actool.Errorf("content_base64 解码失败：" + err.Error()), nil
				}
			}
			if err := sess.WriteFile(ctx, strings.TrimSpace(a.Path), data); err != nil {
				return actool.Errorf("写入失败：" + err.Error()), nil
			}
			s.sessStore.Touch(ctx, a.SessionID)
			return jsonResult(map[string]any{"bytes": len(data), "path": a.Path})
		},
	})
}

// lookupSession 从注册表取会话；查无返回带语义错误。
func (s *Server) lookupSession(id int64) (session.Session, error) {
	if id <= 0 {
		return nil, fmt.Errorf("session_id 必填且 > 0")
	}
	sess, ok := s.sessReg.Get(id)
	if !ok {
		return nil, fmt.Errorf("session %d 不存在（未登记/已删除/进程重启后恢复失败）,请用 register_session 重新登记", id)
	}
	return sess, nil
}

// truncateOutput 截断超长输出并标注。
func truncateOutput(s string) string {
	if len(s) <= maxSessionToolOutput {
		return s
	}
	return s[:maxSessionToolOutput] + fmt.Sprintf("\n…[输出截断：共 %d 字节，仅返回前 %d]", len(s), maxSessionToolOutput)
}

// seedSessionTools 把四个会话工具 seed 进 tools 表、默认绑定 worker
// （与 stage_share 同一套 SeedTool 首插入语义：老库的用户编辑不被覆盖）。
func (s *Server) seedSessionTools() {
	// worker 做内网作业；mainagent 用于「绑定 WebShell 的 AI 会话」（WebShell 页的
	// 「用 AI 对话操作」默认开 mainagent 会话，工具门控把它的 session_id 收窄到那条马）。
	workerAgents, _ := json.Marshal([]string{"worker", "mainagent"})
	for _, t := range s.sessionTools() {
		schema, _ := json.Marshal(t.InputSchema())
		if err := s.m.PG().SeedTool(t.Name(), t.Description(), schema, workerAgents); err != nil {
			log.Printf("[tools] seed %s 失败： %v", t.Name(), err)
		}
	}
	// SeedTool 是「首插不改」：老库里已有的工具行不会补新 agent 绑定。
	// 这里用幂等的 AddAgentToToolBinding 把 mainagent 补上——WebShell 页的
	// 「用 AI 对话操作」默认开 mainagent 会话，没有这个绑定它就调不到这三个工具。
	if err := s.m.PG().AddAgentToToolBinding("mainagent", sessionToolKeys(s.sessionTools())); err != nil {
		log.Printf("[tools] 给 mainagent 补会话/WebShell 工具绑定失败： %v", err)
	}
}

// sessionToolKeys 取工具名清单（补绑定时用）。
func sessionToolKeys(tools []actool.CoreTool) []string {
	keys := make([]string, 0, len(tools))
	for _, t := range tools {
		keys = append(keys, t.Name())
	}
	return keys
}

// taskIntranet 判定一个任务是否处于内网期：它名下是否有存活的立足点会话。
//
// 用途是选 worker 的提示词正文（worker.intranet 变体）。判据只看「有没有活着
// 的会话」，不看有没有真的在扫内网 —— 有了立足点才有内网可谈，而把它做成
// 「检测到内网流量才切」会让正文在关键时刻刚出现，模型已经按基础正文走完了。
//
// 判据两条，命中任一即内网期：本任务有存活隧道（tunnels 表），或本任务有存活
// 立足点会话。隧道也算，是因为隧道本身就是「已经进了内网」的证据 —— 有隧道
// 但会话恰好刚死时，正文不该退回基础版。
//
// 按 taskID 做 2s 短缓存（写侧由 session/tunnel 变更即时清理或自然过期），避免
// 1000 个 worker 同时启动时对 tunnels / sessions 表打 2000 次查询。
type intranetCacheEntry struct {
	val bool
	exp time.Time
}

var intranetCache sync.Map // taskID -> intranetCacheEntry

const intranetCacheTTL = 2 * time.Second

func invalidateTaskIntranetCache(taskID int64) {
	if taskID <= 0 {
		intranetCache.Range(func(k, _ any) bool {
			intranetCache.Delete(k)
			return true
		})
		return
	}
	intranetCache.Delete(taskID)
}

func (s *Server) taskIntranet(taskID int64) bool {
	if taskID <= 0 {
		return false
	}
	now := time.Now()
	if v, ok := intranetCache.Load(taskID); ok {
		e := v.(intranetCacheEntry)
		if now.Before(e.exp) {
			return e.val
		}
	}
	res := s.taskIntranetUncached(taskID)
	intranetCache.Store(taskID, intranetCacheEntry{val: res, exp: now.Add(intranetCacheTTL)})
	return res
}

func (s *Server) taskIntranetUncached(taskID int64) bool {
	if s.tunnels != nil {
		if recs, err := s.tunnels.TaskRecords(s.ctx, taskID); err == nil {
			for _, r := range recs {
				if r.State == db.TunnelAlive {
					return true
				}
			}
		}
	}
	if s.sessStore == nil {
		return false
	}
	ok, err := s.sessStore.HasAliveForTask(s.ctx, taskID)
	if err != nil {
		// 不静默：这个判定只影响「用哪份提示词正文」，出错时退回基础正文是对的，
		// 但一行日志都不留会让「内网纪律为什么不生效」变成纯猜谜。
		log.Printf("[intranet] 任务 %d 立足点判定失败，按非内网期处理: %v", taskID, err)
		return false
	}
	return ok
}
