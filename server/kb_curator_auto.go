package server

import (
	"log"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// kbCuratorAgentKey 是「入库员」的 agent key。它在 skill 库里恒有定义，
// 这里只做字符串复用，避免拼写漂移。
const kbCuratorAgentKey = "kb_curator"

// kbCuratorFiredSetting 记录"哪些 finding 已经派过入库员"。
//
// 用 settings 存一行逗号分隔的 id 集合，而不是内存 map：验证完成可能发生在
// 任意一次服务重启前后，内存集合一重启就清空，会把同一批漏洞重新派一遍，
// 白白烧一堆 LLM 调用。集合只增不减，量与漏洞数同阶（几千个 id ≈ 几十 KB）。
const kbCuratorFiredSetting = "kb_curator_fired_findings"

// maybeDispatchKBCurator 在漏洞**验证通过**之后派一次「入库员」，把这条 POC
// 沉淀进跨标靶知识库。
//
// 为什么挂在这里而不是 on_finding 触发器上：
//
//	on_finding 在"发现漏洞"的瞬间就触发，那时还没验证 —— 入库员拿到的可能是
//	误报。知识库是长期复用的弹药，塞进假 POC 比塞不进去更糟。所以必须等
//	verifier 给出 verified 结论、findings.status 落成 confirmed 之后再派。
//
// 每个 finding 只派一次：同一漏洞被反复验证（重试验证）不该反复入库。
func (s *Server) maybeDispatchKBCurator(checkID int64) {
	if checkID <= 0 || s.m == nil || s.m.pg == nil {
		return
	}

	// 1) 只认「已完成 + verified」的检查
	var (
		findingID int64
		verdict   string
	)
	err := s.m.pg.QueryRow(`
SELECT finding_id, COALESCE(verdict,'')
FROM finding_checks
WHERE id=$1 AND status='completed'`, checkID).Scan(&findingID, &verdict)
	if err != nil {
		return
	}
	if verdict != "verified" {
		return
	}

	// 2) 去重：这个 finding 已经派过就不再来一次
	if !s.markKBCuratorFired(findingID) {
		return
	}

	// 3) agent 不在（被用户删了）就别建会话
	agent, err := s.m.pg.GetAgentByKey(kbCuratorAgentKey)
	if err != nil || agent == nil {
		log.Printf("[kb_curator] agent 不存在，跳过 finding %d 的自动入库", findingID)
		return
	}

	f, err := s.m.pg.GetFinding(findingID)
	if err != nil || f == nil {
		log.Printf("[kb_curator] 读取 finding %d 失败: %v", findingID, err)
		return
	}

	// 4) 拼一条自足的消息：入库员只有 kb_search/kb_get/kb_add，读不到 findings 表，
	//    所以 POC 的要素必须在消息里给全，否则它只能瞎猜或拒绝落库。
	var taskID int64
	var taskDesc, taskGoal string
	if f.TaskID != nil {
		taskID = *f.TaskID
		if t, ok := s.m.Task(strconv.FormatInt(taskID, 10)); ok && t != nil {
			taskDesc = t.Description
			taskGoal = t.Goal
		}
	}

	msg := kbCuratorIngestMessage(f, taskID)
	title := "自动入库 · finding#" + strconv.FormatInt(findingID, 10)
	// 派发前确认触发队列就绪。StartTriggeredRun 会直接写 triggerQ/triggerCfg，
	// 而这两个 map 只在 server.New() 里初始化；构造不完整的 Server（单测、未来
	// 别的新入口）走到这里会 panic —— assignment to entry in nil map。
	// 知识沉淀是锦上添花，绝不能把进程打崩：不完整就只记一行跳过。
	if s.chatAgentRef() == nil || s.triggerQ == nil {
		log.Printf("[kb_curator] 运行时就绪不足（无 LLM 或队列未初始化），跳过 finding %d 的自动入库", findingID)
		return
	}
	log.Printf("[kb_curator] 派发自动入库：finding %d（%s / %s）", findingID, f.VulnClass, f.Severity)
	s.StartTriggeredRun(kbCuratorAgentKey, title, msg, taskID, true, taskDesc, taskGoal)
}

// kbCuratorIngestMessage 把一条已验证漏洞整理成入库员能直接执行的材料。
//
// 三件套（category / engagement / asset_target）必须显式给出 —— kb_add 缺项直接拒，
// 让 agent 自己去猜等于白跑一轮。
func kbCuratorIngestMessage(f *db.DBFinding, taskID int64) string {
	var b strings.Builder
	b.WriteString("【自动入库任务】下面这条漏洞已经过验证（finding_checks.verdict=verified，")
	b.WriteString("findings.status=confirmed）。请把它沉淀进知识库，供以后打同类目标时复用。\n\n")

	b.WriteString("漏洞要素：\n")
	b.WriteString("- finding_id: " + strconv.FormatInt(f.ID, 10) + "\n")
	if taskID > 0 {
		b.WriteString("- 来源任务: task#" + strconv.FormatInt(taskID, 10) + "\n")
	}
	if f.Name != "" {
		b.WriteString("- 名称: " + f.Name + "\n")
	}
	b.WriteString("- 类别(vuln_class): " + f.VulnClass + "\n")
	b.WriteString("- 严重度: " + f.Severity + "\n")
	if f.Summary != "" {
		b.WriteString("- 摘要: " + clip(f.Summary, 1200) + "\n")
	}
	// 主仓库 findings 表没有 reproduction 列（改版是后加的），这里不拼该段：
	// 缺了它入库员仍有摘要/证据/报告，不影响沉淀质量，只是少一维结构化复现。
	if f.Evidence != "" {
		b.WriteString("- 证据: " + clip(f.Evidence, 6000) + "\n")
	}
	if f.Report != "" {
		b.WriteString("- 详细报告: " + clip(f.Report, 6000) + "\n")
	}

	b.WriteString("\n落库要求：\n")
	b.WriteString("1. 先用 kb_search 查重（同 vuln_class + 同产品/组件 + 相似利用点就算重复）。")
	b.WriteString("   真重复就说明哪条已有、差异在哪，然后结束，不要硬塞新条目。\n")
	b.WriteString("2. 不重复就 kb_add，且必须显式给出：\n")
	b.WriteString("   · category：从既有分类里选最贴的一个，不能是 other\n")
	b.WriteString("   · asset_target：本次被打的目标（域名/IP/产品名）\n")
	b.WriteString("   · verified: true\n")
	b.WriteString("   · verified_note：写清「哪次验证、看到什么现象、为什么判定成立」\n")
	b.WriteString("   · engagement_id / engagement_name：沿用本条发现所属的任务标识\n")
	b.WriteString("3. 正文要写成「以后照着能复现」的形式：前置条件、请求/命令、判据、")
	b.WriteString("   失败时的常见原因。技术内容保留，客户名和无关资产名去掉。\n")
	b.WriteString("4. 落完把 kb 条目 id 和一句话结论回给我。\n")

	return b.String()
}

// clip 截断过长文本，并在截断处留标记 —— 免得 agent 以为内容就这么短。
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…（已截断，完整内容见漏洞详情）"
}

// markKBCuratorFired 把 findingID 记进已派集合；已存在返回 false。
func (s *Server) markKBCuratorFired(findingID int64) bool {
	if findingID <= 0 {
		return false
	}
	s.kbCuratorMu.Lock()
	defer s.kbCuratorMu.Unlock()

	if s.kbCuratorFired == nil {
		s.kbCuratorFired = map[int64]bool{}
		if raw, _, err := s.m.pg.GetSetting(kbCuratorFiredSetting); err == nil && raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if id, e := strconv.ParseInt(strings.TrimSpace(part), 10, 64); e == nil {
					s.kbCuratorFired[id] = true
				}
			}
		}
	}
	if s.kbCuratorFired[findingID] {
		return false
	}
	s.kbCuratorFired[findingID] = true

	// 回写。集合量小（每 finding 一个整数），整串重写比逐条 INSERT 简单可靠。
	ids := make([]string, 0, len(s.kbCuratorFired))
	for id := range s.kbCuratorFired {
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	if err := s.m.pg.SetSetting(kbCuratorFiredSetting, strings.Join(ids, ",")); err != nil {
		log.Printf("[kb_curator] 记录已派集合失败（下次可能重复派发）: %v", err)
	}
	return true
}

// fixKBCuratorToolBinding 给「入库员」补上三个 kb 工具的绑定。
//
// 为什么需要单独补：seedSubAgent 创建 agent 时会调 AddAgentToToolBinding，
// 而 AddAgentToToolBinding 是 UPDATE tools SET agents=... WHERE key=$2 —— 工具行
// 不存在时命中 0 行，**不报错、静默丢掉绑定**。tools 表里的 kb_* 三行由
// wireTools → BuiltinToolSeeds 写入，启动顺序或老库升级都可能让它们晚于（或早于）
// agent 创建，结果就是入库员有 kb_get/kb_add 却缺 kb_search，查重只能靠 kb_get
// 逐个 key 去猜，效率极低而且容易漏。
//
// 三个都补而不是只补 kb_search：丢 binding 的原因是同一条，只看一个工具会把
// 另一个已丢的绑定漏掉。绑定是幂等的（AddAgentToToolBinding 自带 NOT agents ? 判断）。
func (s *Server) fixKBCuratorToolBinding() {
	const flag = "kb_curator_kbsearch_bind_v1"
	if v, _, _ := s.m.pg.GetSetting(flag); v == "true" {
		return
	}
	if a, _ := s.m.pg.GetAgentByKey(kbCuratorAgentKey); a == nil {
		return // agent 不在，等它 seed 出来再说
	}
	if err := s.m.pg.AddAgentToToolBinding(kbCuratorAgentKey, []string{"kb_search", "kb_get", "kb_add"}); err != nil {
		log.Printf("[kb_curator] 补绑 kb 工具失败: %v", err)
		return
	}
	_ = s.m.pg.SetSetting(flag, "true")
	log.Printf("[kb_curator] 已补绑 kb 工具（查重不再只靠 kb_get 猜 key）")
}
