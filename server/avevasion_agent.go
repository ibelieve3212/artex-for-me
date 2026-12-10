package server

import (
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// avevasionAgentTools 「免杀」的工具绑定（包级变量：种子用它装，测试用它逐个核对
// tools 表里真的有这些 key —— AddAgentToToolBinding 对不存在的 key 是静默跳过，
// 拼错一个字母不会有任何报错，只能靠测试兜住）。
//
// 分类：查现状 → 落库 → 载荷与投递（会话/隧道）→ 流量与知识库 → 武器库（工具免杀二开的样本来源）。
var avevasionAgentTools = []string{
	// 查现状（本任务已有的马 / 工具 / 上传与执行记录）
	"list_facts", "list_findings", "list_task_findings", "list_assets", "node_detail",
	"get_task_node_detail", "get_task_graph",
	"get_task_worker_trace", "list_task_worker_traces", "search_task_worker_traces", "get_worker_trace",
	// 落库（没落库 = 没发生）；免杀本身不是漏洞，不绑 report_finding ——
	// 只往已有漏洞的报告里补「载荷怎么过检测、在哪些引擎什么结果」那一环。
	"record_fact", "confirm_fact", "update_finding_report", "add_task_scope",
	// 载荷与投递：生成马 → 登记会话 → 投文件 → 验证能执行
	"generate_webshell", "register_session", "session_exec", "session_read", "session_write", "session_recon",
	"reverse_listen", "stage_share",
	// 隧道（改造后的工具/样本要在目标侧跑，常与隧道配套）
	"tunnel_deploy", "tunnel_list", "tunnel_probe", "tunnel_teardown", "vps_exec",
	// 流量取证（看马的流量特征）与知识库
	"traffic_search", "traffic_get", "traffic_blob", "kb_search", "kb_get", "kb_add",
	// 武器库：工具免杀二开要有真工具做样本与对照
	"fscan", "chisel", "naabu", "nxc", "impacket", "mimikatz", "pypykatz", "lazagne", "peass", "ligolo_agent",
}

// 「免杀」专用 agent（二开新增）。
//
// 来源：操作员红队侧（DSH）av-evasion preset，改写为 ARTEX 原生口径后作为内置默认提示词。
//
// 在流程中的位置（与 exploit / cloud / reporter 同一族）：
//   - 触发器 on_tool_call(generate_webshell)：载荷「出厂」的时刻来一次 —— 这是唯一频率可控、
//     又正好对着免杀改造对象的钩子。首条消息带载荷上下文，agent 自行判定有无检测压力：
//     有则改造并实测，没有则一句话结束（跳过路径被要求不调工具，token 成本极低）。
//   - 刻意不挂 session_write：投文件在大任务里几十次，逐次触发会烧掉大量空转额度。
//     若以后要「工具上传被杀也自动免杀」，再单独加那条触发器（或改用对话手工投喂）。
//   - 触发器可在「系统 → Agent → 触发器」里停用；停用后仍可在对话里手工用它。
//   - role=assistant：同时出现在对话的 agent 选择器里，可手工投喂。
//   - 开了 interactive_shell（本地编译 / 跑脚本 / 验样本）与 web_search（查手法与检测规则）。
//
// 幂等 + 不覆盖用户改动：flag 守卫只跑一次；key 已被占用（用户手建过）就整段跳过。
func (s *Server) seedAVEvasionAgent() {
	const flag = "avevasion_agent_seed_v1"
	if v, _, _ := s.m.pg.GetSetting(flag); v == "true" {
		return
	}
	defer func() { _ = s.m.pg.SetSetting(flag, "true") }() // 无论成败只尝试一次

	if exist, _ := s.m.pg.GetAgentByKey("avevasion"); exist != nil {
		return // key 已被占用（用户手建过）——不覆盖
	}
	a, err := s.m.pg.CreateAgent("avevasion", "免杀",
		"让载荷在目标环境不被拦：webshell 过检测、可执行程序静态与动态免杀、工具免杀二开、"+
			"过 AMSI/ETW/EDR。生成 webshell 时自动触发（可按需关）。")
	if err != nil {
		log.Printf("[avevasion] 创建 agent 失败: %v", err)
		return
	}
	if err := s.m.pg.SeedPromptIfEmpty(a.ID, agent.AVEvasionDefaultPrompt); err != nil {
		log.Printf("[avevasion] seed prompt 失败: %v", err)
	}

	// 触发运行策略：parallel + none —— 一次载荷触发一个会话。
	// maxParallel=1：本地构建/编译是重活，串行更稳，也避免同时产出一堆样本。
	if err := s.m.pg.SetAgentTriggerBehavior("avevasion", "parallel", "none", 1); err != nil {
		log.Printf("[avevasion] 设置触发运行策略失败: %v", err)
	}
	// 交互式 shell（本地编译链 / 脚本 / 引擎自测）+ 联网搜索（手法与 YARA/Sigma 参考）。
	if err := s.m.pg.SetAgentInteractiveShell("avevasion", true); err != nil {
		log.Printf("[avevasion] 开交互式 shell 失败: %v", err)
	}
	if err := s.m.pg.SetAgentWebSearch("avevasion", true); err != nil {
		log.Printf("[avevasion] 开网络搜索失败: %v", err)
	}

	// 工具绑定：见 avevasionAgentTools 的分类注释。
	if err := s.m.pg.AddAgentToToolBinding("avevasion", avevasionAgentTools); err != nil {
		log.Printf("[avevasion] 绑定工具失败: %v", err)
	}

	// 触发器：生成 webshell 即触发一次判定（工具触发走调度器通用队列，
	// 调度器把本次调用的入参/返回附在消息里）。
	if _, err := s.m.pg.CreateTrigger(&db.AgentTrigger{
		AgentKey:   "avevasion",
		Enabled:    true,
		OnToolCall: true,
		ToolNames:  []string{"generate_webshell"},
		ToolCallMessage: "刚生成了一个 webshell（触发上下文见下）。**这是按需提示，不是每次都做**：" +
			"只有当本任务确实存在检测压力（事实或执行记录里有：马被查杀 / 上传即被删 / 落地文件消失 / " +
			"EDR 或杀软告警 / WAF 拦 payload / 执行被阻断，或操作者明确要求过检测）时才动手做免杀改造；" +
			"否则回一句「本任务无需免杀」立即结束 —— 不要读取数据、不要调用任何工具。",
	}); err != nil {
		log.Printf("[avevasion] 创建触发器失败: %v", err)
	}
	log.Printf("[avevasion] 已预置「免杀」agent（生成 webshell 触发器 + 载荷改造工具绑定）")
}
