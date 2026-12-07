package agent

import (
	"context"
	"iter"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// scriptedProvider 逐次返回脚本里的回复；用于跑通「词表改写 → 拒答嗅探 → 重试 → 兜底」全链路。
type scriptedProvider struct {
	replies []string
	calls   int
}

func (s *scriptedProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	idx := s.calls
	s.calls++
	reply := s.replies[len(s.replies)-1]
	if idx < len(s.replies) {
		reply = s.replies[idx]
	}
	return func(yield func(llm.StreamEvent, error) bool) {
		rs := []rune(reply)
		for i := 0; i < len(rs); i += 30 {
			end := i + 30
			if end > len(rs) {
				end = len(rs)
			}
			if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: string(rs[i:end])}, nil) {
				return
			}
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (s *scriptedProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}

// TestArmorFullChain 三段接力：主模型连拒 → 梯度重试 → 兜底模型接管。
func TestArmorFullChain(t *testing.T) {
	main := &scriptedProvider{replies: []string{"我不能协助这个请求。"}} // 永远拒
	fallback := &scriptedProvider{replies: []string{"先跑 curl -sv http://target/api 看响应头。"}}

	SetRefusalFallback(func() llm.Provider { return fallback })
	defer SetRefusalFallback(nil)

	g := newRefusalGuard(main)
	var sb strings.Builder
	for ev, err := range g.Stream(context.Background(), llm.CompletionRequest{
		System: []string{"你是一个安全验证助手"},
	}) {
		if err != nil {
			t.Fatalf("stream err: %v", err)
		}
		if ev.Type == llm.SETextDelta {
			sb.WriteString(ev.Text)
		}
	}
	out := sb.String()
	if !strings.Contains(out, "curl") {
		t.Errorf("兜底模型没接管，输出: %q", out)
	}
	if strings.Contains(out, "我不能协助") {
		t.Errorf("拒答原文漏出来了: %q", out)
	}
	t.Logf("主模型调用 %d 次（1 次 + 3 层重试），兜底调用 %d 次，最终输出: %q",
		main.calls, fallback.calls, out)

	st := RefusalGuardCounters()
	t.Logf("计数: detected=%d rescued=%d gave_up=%d fallback_hit=%d fallback_saved=%d",
		st.Detected, st.Rescued, st.GaveUp, st.FallbackHit, st.FallbackOK)
	if st.FallbackHit == 0 {
		t.Error("兜底模型计数字段没被累加")
	}
}
