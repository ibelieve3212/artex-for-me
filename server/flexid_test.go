package server

import (
	"encoding/json"
	"testing"
)

// flexInt64 存在的唯一理由是「读出来的 id 能喂回写接口」：
// GET /api/llm/profiles 返回的 id 是字符串，写接口曾经只收数字。
// 这些用例锁住两种形态都收，且三态（缺省 / null / 有值）不被破坏。

func TestFlexInt64AcceptsNumberAndString(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int64
	}{
		{"数字", `12`, 12},
		{"字符串", `"12"`, 12},
		{"带空白的字符串", `" 12 "`, 12},
		{"零", `0`, 0},
		{"零字符串", `"0"`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var v flexInt64
			if err := json.Unmarshal([]byte(c.raw), &v); err != nil {
				t.Fatalf("unmarshal %s: %v", c.raw, err)
			}
			if int64(v) != c.want {
				t.Fatalf("%s → %d, want %d", c.raw, v, c.want)
			}
		})
	}
}

// 空串和 null 都当「未指定」，不报错 —— 前端清空下拉框常发 ""，
// 为此返回 400 会把整个建任务请求打断。
func TestFlexInt64EmptyAndNullAreUnset(t *testing.T) {
	for _, raw := range []string{`""`, `"  "`} {
		var v flexInt64
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatalf("%s 不应报错: %v", raw, err)
		}
		if int64(v) != 0 {
			t.Fatalf("%s → %d, want 0", raw, v)
		}
	}
	// 字段是指针时，null 由 encoding/json 直接置 nil，不进 UnmarshalJSON
	var p *flexInt64
	if err := json.Unmarshal([]byte(`null`), &p); err != nil {
		t.Fatalf("null 不应报错: %v", err)
	}
	if p != nil {
		t.Fatalf("null 应解成 nil 指针，得到 %v", *p)
	}
}

func TestFlexInt64RejectsGarbage(t *testing.T) {
	for _, raw := range []string{`"abc"`, `1.5`, `"1.5"`, `{}`} {
		var v flexInt64
		if err := json.Unmarshal([]byte(raw), &v); err == nil {
			t.Fatalf("%s 应该报错，却解析成 %d", raw, v)
		}
	}
}

// 空串不能把数组带偏：[] 与缺省都要能区分。
func TestFlexInt64Slice(t *testing.T) {
	if got := flexInt64Slice(nil); got != nil {
		t.Fatalf("nil 输入应返回 nil，得到 %v", got)
	}
	empty := []flexInt64{}
	if got := flexInt64Slice(empty); got == nil || len(got) != 0 {
		t.Fatalf("空切片应返回空切片，得到 %v", got)
	}
	var req createTaskReq
	if err := json.Unmarshal([]byte(`{"llm_profile_ids":["3",7]}`), &req); err != nil {
		t.Fatalf("混合形态数组解析失败: %v", err)
	}
	got := flexInt64Slice(req.LLMProfileIDs)
	if len(got) != 2 || got[0] != 3 || got[1] != 7 {
		t.Fatalf("got %v, want [3 7]", got)
	}
}

// 端到端锁住 createTaskReq 的字段：字符串 id 必须能进。
func TestCreateTaskReqAcceptsStringProfileID(t *testing.T) {
	var req createTaskReq
	body := `{"description":"d","goal":"g","llm_profile_id":"4"}`
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("字符串 llm_profile_id 被拒: %v", err)
	}
	if req.LLMProfileID == nil || int64(*req.LLMProfileID) != 4 {
		t.Fatalf("llm_profile_id 解析错误: %v", req.LLMProfileID)
	}
	// 数字形态保持原行为
	var req2 createTaskReq
	if err := json.Unmarshal([]byte(`{"llm_profile_id":9}`), &req2); err != nil {
		t.Fatalf("数字 llm_profile_id 被拒: %v", err)
	}
	if req2.LLMProfileID == nil || int64(*req2.LLMProfileID) != 9 {
		t.Fatalf("数字 llm_profile_id 解析错误: %v", req2.LLMProfileID)
	}
}

// 空串在指针上必须归一成 nil：profile id 从 1 开始，0 不是合法 id，
// 而 "" 解码后正好是 0。若不并掉，入口会拿 [0] 去校验并报「配置不存在」，
// 等于把「清空下拉框」变成 400。
func TestFlexInt64PtrDropsZero(t *testing.T) {
	var v flexInt64
	if err := json.Unmarshal([]byte(`""`), &v); err != nil {
		t.Fatalf(`"" 不应报错: %v`, err)
	}
	if got := flexInt64Ptr(&v); got != nil {
		t.Fatalf(`"" 应归一成 nil，得到 %d`, *got)
	}
	var zero flexInt64 = 0
	if got := flexInt64Ptr(&zero); got != nil {
		t.Fatalf("0 应归一成 nil，得到 %d", *got)
	}
	var one flexInt64 = 7
	if got := flexInt64Ptr(&one); got == nil || *got != 7 {
		t.Fatalf("7 应保留，得到 %v", got)
	}
	if got := flexInt64Ptr(nil); got != nil {
		t.Fatalf("nil 应返回 nil，得到 %v", got)
	}
}

// 数组里的空串同样丢掉，不能让 [""] 变成 [0] 触发校验失败。
func TestFlexInt64SliceDropsZero(t *testing.T) {
	var req createTaskReq
	if err := json.Unmarshal([]byte(`{"llm_profile_ids":["",2,""]}`), &req); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	got := flexInt64Slice(req.LLMProfileIDs)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("got %v, want [2]", got)
	}
}
