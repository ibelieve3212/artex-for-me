package agent

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/Autumn-27/artex/agent/chainskel"
)

// PromptOverride, if set, returns the stored system-prompt template for an agent
// key and whether one exists. The server wires it to the PG agent_prompts table.
// When nil or no override exists, agents use their built-in default prompt — so
// behavior is identical until a user edits a prompt in the UI.
var PromptOverride func(agentKey string) (string, bool)

// Prompt-variable structs — fields mirror each agent's catalog (docs §5a) so a
// user template referencing a catalog variable renders; referencing anything else
// fails template execution and falls back to the built-in default.
type PlannerVars struct{ Goal, Scope, AssetSummary, DataDir, Now string }
type WorkerVars struct{ ProxyAddr, WorkerName, DataDir, Now string; Intranet bool }
type MainVars struct{ Goal, AssetSummary, FindingsSummary, DataDir, Now string }
type GoalsVars struct{ EngagementDescription, DataDir, Now string }

// nowStr is the server-local wall-clock string exposed as the universal {{.Now}}
// prompt variable. renderSystem runs on every agent turn/round, so this is fresh
// each run — a prompt can subtract it from a fixed start stamp to reason about
// elapsed time (e.g. a timed benchmark's "last N hours" window).
func nowStr() string { return time.Now().Format("2006-01-02 15:04:05 MST") }

// renderSystem returns the rendered system-prompt BODY (段 [A]) for agentKey.
// Precedence: the DB-stored template (if any) over the built-in default template
// (def). BOTH are Go templates now — the built-in default is seeded into the DB
// verbatim, so the two paths render identically until a user edits the prompt.
// Rendering always runs (def used to be pre-substituted plain text; it is now a
// {{.Var}} template like the DB one). On any render error we fall back to the
// default template, then to the raw default string — an agent never starts with a
// half-rendered prompt. Callers append the code-owned tail (trafficTool / 中间产物
// 输出规约) AFTER this, so those can't be edited away via the DB body.
func renderSystem(agentKey, def string, vars any) string {
	tmpl := def
	if PromptOverride != nil {
		if t, ok := PromptOverride(agentKey); ok && t != "" {
			tmpl = t
		}
	}
	if out, err := renderTmpl(tmpl, vars); err == nil {
		return out
	}
	// DB template broke (e.g. references an out-of-catalog var) → code default.
	if out, err := renderTmpl(def, vars); err == nil {
		return out
	}
	return def
}

// renderSystemVariant 与 renderSystem 相同，但优先读 agentKey+"."+variant 这条
// DB 正文（如 "worker.intranet"）。变体不存在时退回基础链，因此新增变体不需要
// 同时改 DB —— 没有覆盖就等同于原来的行为。
//
// 存在的理由：worker 在内网期需要多一段「被动侦察优先 / 新网段先审批 / 动静控制」
// 的纪律，但这段文字不能进基础正文 —— 没有立足点的任务看到「本任务已有立足点」
// 就是假的。用变体而不是条件拼字符串，才能让运维单独编辑这段且不影响基础正文。
func renderSystemVariant(agentKey, variant, def string, vars any) string {
	if variant != "" && PromptOverride != nil {
		if t, ok := PromptOverride(agentKey + "." + variant); ok && t != "" {
			if out, err := renderTmpl(t, vars); err == nil {
				return out
			}
		}
	}
	return renderSystem(agentKey, def, vars)
}

var (
	tmplCacheMu sync.RWMutex
	tmplCache   = map[string]*template.Template{}
)

func parseCachedTmpl(tmpl string) (*template.Template, error) {
	tmplCacheMu.RLock()
	t := tmplCache[tmpl]
	tmplCacheMu.RUnlock()
	if t != nil {
		return t, nil
	}
	parsed, err := template.New("p").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return nil, err
	}
	tmplCacheMu.Lock()
	if len(tmplCache) >= 128 {
		clear(tmplCache)
	}
	tmplCache[tmpl] = parsed
	tmplCacheMu.Unlock()
	return parsed, nil
}

func renderTmpl(tmpl string, vars any) (string, error) {
	t, err := parseCachedTmpl(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	b.Grow(len(tmpl) + 256)
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}

// PreviewSystemPrompt 返回某 agent 实际生效的 system prompt（含全部代码固定尾）。
//
// 存在的理由：DB 里存的只是模板正文，真正送到模型的是
// 正文 + artifactSpec + meta 铁律 + 蜜罐纪律 + 破甲预设 拼起来的结果。
// 运维问「那段纪律到底进没进去」时，只看 DB 看不到；看源码又要跟着改动走。
//
// chainTags 只对 worker 有意义：真实运行时 worker 的系统提示尾巴上还挂着
// chainskel 的 L3 骨架和 L4 原文指引（见 worker.go 的 runIntent），这两段的
// 内容取决于意图的 chain_tags。不把 tags 传进来的话，预览永远看不到它们——
// 于是这个接口对「骨架到底进去没有」这个问题恰好答不出来，而它存在的全部
// 意义就是回答这类问题。
//
// 只读，不调模型。goal 为空时用占位串，模板照常渲染。
func PreviewSystemPrompt(agentKey, goal, dataDir, workDir string, chainTags []string) string {
	if goal == "" {
		goal = "（预览：未指定目标）"
	}
	switch agentKey {
	case "planner":
		return plannerSystem(goal, dataDir, workDir)
	case "worker":
		// 预览走基础正文（非内网期）：预览页没有任务上下文，判不了那条任务是不是
		// 已有立足点。要预览内网变体用 "worker.intranet" 这个 key。
		sys := workerSystem("", "", dataDir, workDir, false)
		// 拿 tags 仿一份意图 payload，走的是和运行时同一条链路
		// （chainskel.ForIntent / RefsGuideForIntent 只看 payload 里的
		// chain_tags 与 summary），所以预览拼接顺序必须与 worker.go 一致：
		// 意图块 → 骨架 → 原文指引。
		if len(chainTags) > 0 {
			payload, _ := json.Marshal(map[string]any{
				// summary 刻意不带任何攻击类别关键词：intentCats 在 tags 全非法时
				// 会回退到 summary 关键词匹配（这是有意的兜底，否则 planner 给了
				// 脏 tag 就完全没骨架），一旦预览文案里写了“注入/上传”这类词，
				// 预览就会展示一个运行时不会出现的类别，把排查带偏。
				"summary":    "（预览）按 chain_tags 选取骨架",
				"chain_tags": chainTags,
			})
			sys += "\n\n（预览）意图块：summary=预览，chain_tags=" +
				strings.Join(chainTags, ",") + "\n"
			sys += chainskel.ForIntent(payload)
			sys += chainskel.RefsGuideForIntent(payload)
		}
		return sys
	case "worker.intranet":
		// 内网变体预览：走同一条 workerSystem(intranet=true) 链路，
		// 所以预览看到的段落顺序和运行时逐字一致（含内网红线尾）。
		return workerSystem("", "", dataDir, workDir, true)
	}
	// 其余（auto/pentest/reporter/自定义）走通用助手形态。
	return chatSystem(agentKey, dataDir, workDir)
}
