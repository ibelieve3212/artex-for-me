package db

import (
	"os"
	"path/filepath"
	"testing"
)

// TestBuiltinSkillVisibilityMatchesDisk 守住三件事（不依赖 PG，随时可跑）：
//  1. builtinSkillVisibility 里点名的每一个技能，在 ../skills/<name>/SKILL.md 都真实存在
//     （拼错目录名会导致 DB 里写进幽灵可见性，启动时静默加载失败）；
//  2. 绑定的 agent key 全部属于本仓真实存在的内置或预置 agent（不出现上游已下线的
//     exploit/cloud/avevasion/payout_analyst 等幽灵 key，也不绑给 worker.intranet）；
//  3. 至少覆盖红队执行面、8 个 chains-* 与 playwright-cli，防止回归成「只有 api-recon」。
func TestBuiltinSkillVisibilityMatchesDisk(t *testing.T) {
	skillRoot := filepath.Join("..", "skills")
	entries, err := os.ReadDir(skillRoot)
	if err != nil {
		t.Fatalf("读技能目录 %s 失败: %v", skillRoot, err)
	}
	disk := make(map[string]bool, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(skillRoot, e.Name(), "SKILL.md")); err == nil {
			disk[e.Name()] = true
		}
	}

	// 本仓真实存在的 agent key 集合（worker.intranet 是提示词变体，不允许绑技能）
	validAgents := map[string]bool{
		"goals":       true,
		"planner":     true,
		"mainagent":   true,
		"worker":      true,
		"auto":        true,
		"pentest":     true,
		"reporter":    true,
		"kb_curator":  true,
		"retester":    true,
		"verifier":    true,
		"exploit":     true,
		"cloud":       true,
		"avevasion":   true,
	}

	if len(builtinSkillVisibility) < 40 {
		t.Fatalf("默认绑定技能数过少(%d)，疑似退化成只绑 api-recon", len(builtinSkillVisibility))
	}

	for skillName, agents := range builtinSkillVisibility {
		if !disk[skillName] {
			t.Errorf("builtinSkillVisibility 引用了磁盘不存在的技能 %q", skillName)
		}
		if len(agents) == 0 {
			t.Errorf("技能 %q 绑定了空 agent 列表", skillName)
		}
		seen := make(map[string]bool, len(agents))
		for _, ag := range agents {
			if !validAgents[ag] {
				t.Errorf("技能 %q 绑定了本仓不存在或禁绑的 agent key %q", skillName, ag)
			}
			if seen[ag] {
				t.Errorf("技能 %q 重复绑定了 agent %q", skillName, ag)
			}
			seen[ag] = true
		}
	}

	// 关键必有技能抽检
	mustHave := []string{
		"api-recon", "active-scan", "nuclei-scan", "credential-attack", "unauth-exploit",
		"webshell-toolkit", "chisel-tunnel", "suo5-tunnel", "gogo-scan",
		"chains-recon", "chains-web", "chains-priv", "chains-app", "chains-rev",
		"chains-ad", "chains-meta", "chains-pivot",
		"playwright-cli", "kb-finding-merge", "kbc-pentest-redteam",
	}
	for _, sk := range mustHave {
		if len(builtinSkillVisibility[sk]) == 0 {
			t.Errorf("核心技能 %q 未配置默认可见性", sk)
		}
	}
}
