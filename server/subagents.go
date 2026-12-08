package server

import (
	"log"
	"os"
	"path/filepath"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 「子任务型」agent 的统一装配：建 agent + 种提示词 + 绑工具 + 绑技能/MCP。
//
// 它们不挂自动触发器 —— 岗位定位就是「被主流程或操作者按需拉起」。唯一的例外
// 是 kb_curator：它由 maybeDispatchKBCurator 在「漏洞验证通过」后拉起（见
// kb_curator_auto.go），那才是它存在的全部理由。
//
// 幂等 + 不覆盖用户改动：每个 key 一个 flag 守卫，只跑一次；key 已被占用就整段跳过。

// subAgentSpec 是 subagent 的共同装配参数。
type subAgentSpec struct {
	flag, key, name, desc, prompt string
	tools                         []string // tools 表的 key 绑定
	skills                        []string // 技能目录名（agent_skill_visibility）
	mcps                          []string // MCP server 名（按名解析成 id，环境无关）
	webSearch                     bool
}

// seedSubAgent 按 spec 建/绑一个 subagent；返回建好的 agent（已存在或建失败时 nil）。
func (s *Server) seedSubAgent(spec subAgentSpec) *db.Agent {
	if v, _, _ := s.m.pg.GetSetting(spec.flag); v == "true" {
		return nil
	}
	defer func() { _ = s.m.pg.SetSetting(spec.flag, "true") }() // 无论成败只尝试一次

	if exist, _ := s.m.pg.GetAgentByKey(spec.key); exist != nil {
		return nil // key 已被占用（用户手建过）——不覆盖
	}
	a, err := s.m.pg.CreateAgent(spec.key, spec.name, spec.desc)
	if err != nil {
		log.Printf("[%s] 创建 agent 失败: %v", spec.key, err)
		return nil
	}
	if err := s.m.pg.SeedPromptIfEmpty(a.ID, spec.prompt); err != nil {
		log.Printf("[%s] seed prompt 失败: %v", spec.key, err)
	}
	// 交互式 shell：这些岗位都要在会话工作目录里跑命令（读样本 / grep 源码 / 跑 dry-run）。
	if err := s.m.pg.SetAgentInteractiveShell(spec.key, true); err != nil {
		log.Printf("[%s] 开交互式 shell 失败: %v", spec.key, err)
	}
	if spec.webSearch {
		if err := s.m.pg.SetAgentWebSearch(spec.key, true); err != nil {
			log.Printf("[%s] 开网络搜索失败: %v", spec.key, err)
		}
	}
	if err := s.m.pg.AddAgentToToolBinding(spec.key, spec.tools); err != nil {
		log.Printf("[%s] 绑定工具失败: %v", spec.key, err)
	}
	if len(spec.skills) > 0 {
		if err := s.m.pg.SetAgentSkillVisibility(a.ID, spec.skills); err != nil {
			log.Printf("[%s] 绑定技能失败: %v", spec.key, err)
		}
		// 部署侧缺技能只提示不阻断：技能目录是可裁剪的（用户可能只装了部分），
		// 少了就在界面上看不到这一项，不该因此让整个种子失败。
		if s.skillDir != "" {
			for _, sk := range spec.skills {
				if _, err := os.Stat(filepath.Join(s.skillDir, sk, "SKILL.md")); err != nil {
					log.Printf("[%s] 提示：技能 %q 不在本机技能目录，界面里不会出现（补进 %s 即可）",
						spec.key, sk, s.skillDir)
				}
			}
		}
	}
	if len(spec.mcps) > 0 {
		var ids []int64
		all, err := s.m.pg.ListMCP()
		if err != nil {
			log.Printf("[%s] 读 MCP 列表失败: %v", spec.key, err)
		} else {
			want := map[string]bool{}
			for _, n := range spec.mcps {
				want[n] = true
			}
			for _, m := range all {
				if want[m.Name] {
					ids = append(ids, m.ID)
				}
			}
			if len(ids) != len(spec.mcps) {
				log.Printf("[%s] 部分 MCP 不存在（已绑 %d/%d）：%v", spec.key, len(ids), len(spec.mcps), spec.mcps)
			}
		}
		if len(ids) > 0 {
			if err := s.m.pg.SetAgentVisibilityKind(a.ID, "mcp", ids); err != nil {
				log.Printf("[%s] 绑定 MCP 可见性失败: %v", spec.key, err)
			}
		}
	}
	log.Printf("[%s] 已预置「%s」agent（工具 %d / 技能 %d / MCP %d）",
		spec.key, spec.name, len(spec.tools), len(spec.skills), len(spec.mcps))
	return a
}

// seedKBCuratorAgent 预置「入库员」agent：把投喂的材料整理成 KB 条目并落库。
//
// 只在两处被拉起：对话里手动点名（人投喂脚本/请求包/复盘笔记）；以及
// maybeDispatchKBCurator 在漏洞验证通过后自动派一次。它不做渗透。
func (s *Server) seedKBCuratorAgent() {
	s.seedSubAgent(subAgentSpec{
		flag: "kb_curator_agent_seed_v1", key: "kb_curator", name: "入库员",
		desc:   "把投喂的脚本/请求/复盘/CVE 说明整理成知识库条目：查重、归类、规范化字段、落库（manual 模式）。",
		prompt: agent.KBCuratorDefaultPrompt,
		tools:  []string{"kb_search", "kb_get", "kb_add"},
		// CVE/组件元信息核对需要联网；不绑技能，它不参与渗透。
		webSearch: true,
	})
}
