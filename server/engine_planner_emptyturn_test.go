package server

import (
	"context"
	"iter"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// 端到端回归：planner 轮必须和 worker 意图走同一条「空转续跑」闸。
//
// 事故形态（screenshots 里那种）：规划轮只输出思考、既无正文也无工具，harness 把
// 它当作自然结束(ReasonCompleted)并以空 summary 收场，整轮 0 意图 0 结论；随后没有
// 任何 edge 触发，只能等下一次心跳(默认 10min)再空转一次。原因是 opts.Hooks 只在
// worker 侧设置，planner 传 nil → harness 的 Stop 钩子根本不会被调用。

// planningProvider 模拟「只想不做」的模型：每轮都只吐思考 + end_turn，除非被续跑
// 指令推了一把——这里用轮次近似：第 2 轮起改为给正文，断言这次推送确实改变了行为。
type planningProvider struct{ turns *int32 }

func (p planningProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		events := []llm.StreamEvent{
			{Type: llm.SEThinkingDelta, Text: "Let me think about the current situation carefully."},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		}
		if atomic.AddInt32(p.turns, 1) > 1 {
			events = []llm.StreamEvent{
				{Type: llm.SETextDelta, Text: "已产出意图"},
				{Type: llm.SEMessageDelta, StopReason: "end_turn"},
			}
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p planningProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(context.Background(), req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

// runPlanningTurn 跑一轮最小规划，返回终态正文、终态原因和实际模型回合数。
func runPlanningTurn(t *testing.T, hooks harness.HookRunner) (string, harness.TerminalReason, int32) {
	t.Helper()
	var turns int32
	s := agentcore.NewSession(agentcore.Options{
		Provider: planningProvider{turns: &turns},
		Hooks:    hooks,
		MaxTurns: 4,
	})
	defer s.Close()
	var (
		final  string
		reason harness.TerminalReason
	)
	for ev, err := range s.Prompt(context.Background(), "据上面的态势，判定目标并规划下一步") {
		if err != nil {
			t.Fatalf("prompt: %v", err)
		}
		if ev.Kind == harness.KindResult && ev.Terminal != nil {
			final, reason = ev.Terminal.Text, ev.Terminal.Reason
		}
	}
	return final, reason, turns
}

func TestPlannerSteerHooksNudgesEmptyPlanRound(t *testing.T) {
	t.Run("没有钩子时整轮空转收场(修复前的形态)", func(t *testing.T) {
		final, reason, turns := runPlanningTurn(t, nil)
		if reason != harness.ReasonCompleted {
			t.Fatalf("终态 = %q, want completed", reason)
		}
		if final != "" {
			t.Fatalf("正文 = %q, want 空(这正是事故形态)", final)
		}
		if turns != 1 {
			t.Fatalf("模型回合 = %d, want 1", turns)
		}
	})

	t.Run("挂上 plannerSteerHooks 后空转被推一把并继续", func(t *testing.T) {
		hooks := plannerSteerHooks(&Engine{}, &Task{ID: "42"})
		final, reason, turns := runPlanningTurn(t, hooks)
		if reason != harness.ReasonCompleted {
			t.Fatalf("终态 = %q, want completed", reason)
		}
		if final != "已产出意图" {
			t.Fatalf("正文 = %q, want 续跑后的产出", final)
		}
		if turns != 2 {
			t.Fatalf("模型回合 = %d, want 2(空转 + 被推后的那一轮)", turns)
		}
		if n := hooks.nudges.Load(); n != 1 {
			t.Fatalf("续跑注入次数 = %d, want 1", n)
		}
	})

	// planner 不吃 guard、也没有 steer 队列，drain 给的是空函数——PreToolUse 每秒
	// 都在调，绝不能是 nil（nil 会直接 panic 掉整轮）。
	t.Run("planner 钩子的 PreToolUse 不因 drain/inner 为空而崩", func(t *testing.T) {
		hooks := plannerSteerHooks(&Engine{}, &Task{ID: "42"})
		block, msg, out := hooks.PreToolUse(context.Background(), "add_intent", []byte(`{}`))
		if block || msg != "" || out != nil {
			t.Fatalf("空 drain 不该拦工具: block=%v msg=%q", block, msg)
		}
	})
}
