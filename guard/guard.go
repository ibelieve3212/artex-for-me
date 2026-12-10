// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through the PreToolUse hook before executing.
// (The RoE authorization-scope mechanism was removed; a replacement may be added
// later.) Destructive/exfil gating is no longer hard-coded here — it lives in the
// DB intercept rules (seeded as ordinary [内置] rules, so users can disable or
// delete them), evaluated via applyIntercept.
package guard

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/hook"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// Guard enforces the side-effect policy via agent-core hooks.
type Guard struct {
	mu          sync.Mutex
	audit       []AuditEntry
	attrib      map[string]int // failure attribution counts (Observer / G5)
	reg         *hook.Registry
	interceptor *intercept.Interceptor // optional; nil disables user-configured rules
	// policy 是跨 agent 的全局命令闸门（并发上限/排队上限/爆破拦截）。
	// nil = 不做限制，行为与旧版一致。
	policy *Policy
	// slotsHeld 是本 Guard 当前占着、尚未在 PostToolUse 归还的槽数。
	// 用计数而不是布尔：同一个 Guard 上可能有多条调用在飞（并行工具调用）。
	slotsHeld int
}

// New creates a Guard without user-configured intercept rules (used for pentest
// tasks where the Interceptor is not yet available).
func New() *Guard { return newGuard(nil) }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard { return newGuard(ic) }

func newGuard(ic *intercept.Interceptor) *Guard {
	g := &Guard{attrib: map[string]int{}, interceptor: ic}
	g.reg = hook.NewRegistry().
		On(hook.PreToolUse, g.preToolUse).
		On(hook.PostToolUse, g.postToolUse).
		// 工具执行失败走的是 PostToolUseFailure，不是 PostToolUse。不注册这条，
		// 每次失败的命令都会永久漏掉一个槽 —— 跑几十条错命令后所有 worker 卡死。
		On(hook.PostToolUseFailure, g.postToolUse)
	return g
}

// SetPolicy 装上全局命令闸门。server 在装配时调用一次；运行期改设置走
// Policy 自己的 SetMax/SetQueueCap/SetBruteForceBlock。
func (g *Guard) SetPolicy(p *Policy) { g.policy = p }

// Policy 返回当前闸门（可能为 nil）。
func (g *Guard) Policy() *Policy { return g.policy }

// Hooks returns the hook registry to attach to an agent session.
func (g *Guard) Hooks() *hook.Registry { return g.reg }

func (g *Guard) preToolUse(ctx context.Context, ev hook.Event) hook.Result {
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating is no
	// longer hard-coded here — it now lives in the DB intercept rules, evaluated by
	// applyIntercept below. Other tools record an empty command.
	var cmd string
	switch ev.ToolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Text
	}
	// 全局命令闸门：拦截规则先判，判过之后才占执行槽 —— 否则被拦的调用会白占
	// 一个槽，还会因为拿不到 PostToolUse 而泄漏（见 Policy.reclaimLocked）。
	if cmd != "" && g.policy != nil && g.policy.BruteForceBlockEnabled() {
		if blocked, why := ClassifyBruteForce(cmd, config.BruteSampleAllow); blocked {
			g.record(ev.ToolName, "block", why, cmd)
			return hook.Result{Decision: "block", Message: systemBlockMessage(why + "；平台已开启暴力破解拦截，少量样本（≤" +
				itoa(config.BruteSampleAllow) + " 次）仍可尝试")}
		}
	}
	if res := g.applyIntercept(ctx, ev); res.Decision == "block" {
		g.record(ev.ToolName, "block", res.Message, cmd)
		return res
	}
	// 通过所有拦截后才排队占槽。
	if cmd != "" && g.policy != nil {
		if err := g.policy.Acquire(ctx); err != nil {
			why := "全局命令并发已满（排队上限已达），本次未执行"
			if errors.Is(err, ErrQueueFull) {
				why = "全局命令并发 " + itoa(g.policy.Stats().Max) + " 已满且排队已达上限，本次未执行"
			}
			g.record(ev.ToolName, "block", why, cmd)
			return hook.Result{Decision: "block", Message: systemBlockMessage(why)}
		}
		g.mu.Lock()
		g.slotsHeld++
		g.mu.Unlock()
	}
	g.record(ev.ToolName, "allow", "", cmd)
	return hook.Result{}
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
func (g *Guard) applyIntercept(ctx context.Context, ev hook.Event) hook.Result {
	if g.interceptor == nil {
		return hook.Result{}
	}
	if !g.interceptor.IsToolEnabled(ev.ToolName) {
		return hook.Result{}
	}
	ctx = intercept.WithCall(ctx, ev.ToolName, ev.Input)
	dec, matched := g.interceptor.Match(ev.ToolName, ev.Input)
	if !matched {
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(ctx, ev.ToolName, ev.Input)
		if !judged {
			return hook.Result{}
		}
		dec = d
	}
	switch dec.Action {
	case "deny":
		// 观测:deny 命中不阻塞审批,直接记一条 denied（历史/任务拦截页可见）。
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "denied")
		return g.block(ev.ToolName, systemBlockMessage(dec.Message), "")
	case "allow":
		// Record explicit rule and model approvals so review details remain auditable.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "allowed")
		return hook.Result{}
	case "ask":
		// If the worker context is already cancelled (task stopped / killed), block
		// immediately without creating a pending record — avoids orphaned DB entries
		// and makes execOne complete fast, reducing the race against drainSynthetic.
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage("工作已取消，平台安全管控阻止执行"), "")
		}
		convID := intercept.ConvIDFromContext(ctx)
		if !g.interceptor.HandleAsk(ctx, convID, dec, ev.ToolName, ev.Input) {
			return g.block(ev.ToolName, systemBlockMessage("人工审批未通过（用户拒绝或审批超时）"), "")
		}
		return hook.Result{}
	}
	return hook.Result{}
}

// systemBlockMessage frames an intercept block as an ARTEX platform-governance
// decision so the agent does not mistake it for a target-side defense.
//
// The bare reasons ("禁止执行此工具" / "用户拒绝") read exactly like a WAF/403 on
// the target, so a pentest agent's instinct is to bypass them — rewrite the
// command, swap the payload, re-encode, retry. That is both futile (the platform
// blocks the class of action, not one string) and wrong (it's a policy decision,
// not an obstacle to defeat). This prefix states plainly that the block comes
// from the platform, is not the target's protection, and that the operation is
// forbidden — so the agent pivots to another approach instead of evading it.
// Audit/history rows keep the raw reason (see Interceptor.Log); only the
// model-facing tool_result carries this framing.
func systemBlockMessage(reason string) string {
	return "【ARTEX 平台管控·非目标防御】此调用被平台拦截。" +
		"原因：" + reason + "。此操作被禁止。"
}

// itoa 避免每处都 import strconv 的噪音。
func itoa(n int) string { return strconv.Itoa(n) }

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// postToolUse is the Observer failure-attribution hook (G5): it classifies tool
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
// releaseSlot 归还一个执行槽（若有）。PostToolUse 与 PostToolUseFailure 都调它。
func (g *Guard) releaseSlot() {
	if g.policy == nil {
		return
	}
	g.mu.Lock()
	held := g.slotsHeld
	if held > 0 {
		g.slotsHeld--
	}
	g.mu.Unlock()
	if held > 0 {
		g.policy.Release()
	}
}

func (g *Guard) postToolUse(_ context.Context, ev hook.Event) hook.Result {
	// 先还槽，再做归因：还槽不能依赖后面任何分支提前 return，否则槽泄漏。
	g.releaseSlot()
	if ev.ToolName != "Bash" {
		return hook.Result{}
	}
	class := "ok"
	switch {
	case reBlocked.Match(ev.Result):
		class = "blocked"
	case ev.IsError:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
	return hook.Result{}
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) block(tool, reason, cmd string) hook.Result {
	g.record(tool, "block", reason, cmd)
	return hook.Result{Decision: "block", Message: reason}
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}
