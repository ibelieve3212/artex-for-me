package server

import (
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// cloudAgentTools 「云安全接管」的工具绑定（包级变量：种子用它装，测试用它逐个核对
// tools 表里真的有这些 key —— AddAgentToToolBinding 对不存在的 key 是静默跳过，
// 拼错一个字母不会有任何报错，只能靠测试兜住）。
//
// 分类：查库与态势 → 落库 → 范围登记 → 流量取证 → 知识库 → 内网作战（云主机接管后接同一套台账）
// → 武器库（云主机提权 / 横向 / 内网趟面）。
var cloudAgentTools = []string{
	// 查库与态势（先查库，不重复打）
	"list_findings", "list_task_findings", "list_assets", "insert_assets", "node_detail",
	"get_task_node_detail", "get_task_graph", "graph_overview", "list_facts",
	"list_credentials", "credential_reuse_plan", "list_untested_assets", "list_companies",
	// 落库（没落库 = 没发生）
	"record_fact", "confirm_fact", "report_finding", "update_finding_report", "add_credential",
	// 范围登记（需要扩 scope 时提登记，不绕过 guard）
	"add_task_scope", "add_company_scope",
	// 流量取证与绑定
	"traffic_search", "traffic_get", "traffic_blob", "get_finding_traffic", "bind_finding_traffic",
	// 知识库（动手前先查、走通后回填）
	"kb_search", "kb_get", "kb_add",
	// 内网作战：云主机拿到会话后的统一入口
	"register_session", "session_exec", "session_read", "session_write", "session_recon",
	"generate_webshell", "reverse_listen",
	"tunnel_deploy", "tunnel_list", "tunnel_probe", "tunnel_teardown",
	"vps_exec", "stage_share",
	// 武器库（云主机提权 / 横向 / 内网趟面）
	"naabu", "fscan", "chisel", "impacket", "nxc", "lazagne", "peass", "ligolo_agent",
}

// 「云安全接管」专用 agent（二开新增）。
//
// 来源：操作员红队侧（DSH）cloud-security preset，改写为 ARTEX 原生口径后作为内置默认提示词。
//
// 在流程中的位置（与 exploit / reporter / verifier 同一族）：
//   - 触发器 on_tool_call(add_credential)：任务里一旦有凭据落库，就自动起一个会话核对它是不是
//     云凭据（AK/SK、STS、云 API Key…）——是则做云侧接管，不是则一句话结束。这个事件精确且低频：
//     凭据本来就是任务里的稀有事件，而「AK/SK 泄露 → 云上接管」是它唯一的高价值入口。
//   - 触发器可在「系统 → Agent → 触发器」里停用；停用后仍可在对话里手工用它。
//   - role=assistant：同时出现在对话的 agent 选择器里，可手工投喂。
//   - 开了 interactive_shell（PTY 会话工具族）与 web_search，并绑定云路径需要的工具。
//
// 幂等 + 不覆盖用户改动：flag 守卫只跑一次；key 已被占用（用户手建过）就整段跳过。
func (s *Server) seedCloudAgent() {
	const flag = "cloud_agent_seed_v1"
	if v, _, _ := s.m.pg.GetSetting(flag); v == "true" {
		return
	}
	defer func() { _ = s.m.pg.SetSetting(flag, "true") }() // 无论成败只尝试一次

	if exist, _ := s.m.pg.GetAgentByKey("cloud"); exist != nil {
		return // key 已被占用（用户手建过）——不覆盖
	}
	a, err := s.m.pg.CreateAgent("cloud", "云安全接管",
		"把云上的攻击路径走通：AK/SK 与凭据泄露 → 身份 → 权限 → 资源 → 影响；"+
			"对象存储 / 实例元数据 / 云主机 / 数据库 / 容器集群接管。凭据落库时自动触发。")
	if err != nil {
		log.Printf("[cloud] 创建 agent 失败: %v", err)
		return
	}
	if err := s.m.pg.SeedPromptIfEmpty(a.ID, agent.CloudDefaultPrompt); err != nil {
		log.Printf("[cloud] seed prompt 失败: %v", err)
	}

	// 触发运行策略：parallel + none —— 一次凭据触发一个会话、多条凭据并发各跑各的。
	// merge 必须为 none：否则默认 all 会把一串凭据合并成一次运行，判定就串了。
	// maxParallel=2：云 API 调用有限速与账单，并发压低。
	if err := s.m.pg.SetAgentTriggerBehavior("cloud", "parallel", "none", 2); err != nil {
		log.Printf("[cloud] 设置触发运行策略失败: %v", err)
	}
	// 交互式 shell（跑云 CLI / python 脚本）+ 联网搜索（查各厂商 API 与利用手法）。
	if err := s.m.pg.SetAgentInteractiveShell("cloud", true); err != nil {
		log.Printf("[cloud] 开交互式 shell 失败: %v", err)
	}
	if err := s.m.pg.SetAgentWebSearch("cloud", true); err != nil {
		log.Printf("[cloud] 开网络搜索失败: %v", err)
	}

	// 工具绑定：见 cloudAgentTools 的分类注释。
	if err := s.m.pg.AddAgentToToolBinding("cloud", cloudAgentTools); err != nil {
		log.Printf("[cloud] 绑定工具失败: %v", err)
	}

	// 触发器：凭据落库即触发（工具触发走调度器通用队列，ToolCallMessage 作为首条消息前缀，
	// 调度器会把本次调用的入参/返回附在消息里，所以它能看到凭据详情）。
	if _, err := s.m.pg.CreateTrigger(&db.AgentTrigger{
		AgentKey:   "cloud",
		Enabled:    true,
		OnToolCall: true,
		ToolNames:  []string{"add_credential"},
		ToolCallMessage: "刚有凭据落库（触发上下文见下，含本次凭据的入参与返回）。" +
			"**先判定它是不是云凭据**（AK/SK、STS 临时凭据、云 API Key、云账号口令、实例角色凭据…）：" +
			"是 → 立刻按工作顺序做云侧接管：先用只读接口确认身份与权限范围，再评估可达资源，" +
			"把路径四要素（身份→权限→资源→影响）走成闭环并落库；" +
			"不是 → 回一句「非云凭据，不适用」立即结束，不要读取数据、不要调用任何工具。",
	}); err != nil {
		log.Printf("[cloud] 创建触发器失败: %v", err)
	}
	log.Printf("[cloud] 已预置「云安全接管」agent（凭据落库触发器 + 云路径工具绑定）")
}
