package server

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// flexInt64 是「JSON 数字和 JSON 字符串都收」的 int64。
//
// 为什么需要：LLM 配置(profile)的 id 在响应里是字符串（见 dto.LLMProfileDTO.ID，
// 用字符串是为了避开 JS 数字精度），而请求侧的 llm_profile_id 声明成 *int64 ——
// 客户端把 GET /api/llm/profiles 拿到的 id 原样回传就直接 400：
//
//	bad json: json: cannot unmarshal string into Go struct field
//	createTaskReq.llm_profile_id of type int64
//
// 也就是「读出来的 id 喂不回写接口」，这是接口自相矛盾，不是调用方的错。
// web 端现在靠 Number(id) 手工绕（见 api.ts 的 activateLLMProfile），任何
// 非 web 客户端都会踩。这里放宽成两者都收：数字保持原行为，字符串按十进制
// 解析，空串视为未指定（等价于字段缺省）；只收纯十进制数字串，
// "+4"、"007"、" 4 " 这类非规范写法一律拒。
type flexInt64 int64

// UnmarshalJSON 实现「数字 / 字符串」双收。
// 注意：字段声明成 *flexInt64 时，JSON null 会被 encoding/json 直接置成 nil
// 指针，不会走到这里 —— 三态（缺省 / null / 有值）的语义因此保持不变。
func (f *flexInt64) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		return nil
	}
	quoted := raw[0] == '"'
	if quoted {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if strings.TrimSpace(s) == "" { // 空串/纯空白当未指定，不要 400 打断整个请求
			return nil
		}
		// 这里刻意不做 TrimSpace：带首尾空白的 " 4 " 与 "+4"、"007" 同属
		// 非规范写法，收下它只会让同一个 id 出现多种等价形态。
		raw = s
	}
	// 只收纯十进制数字串：不接受 Go 允许的 "+4"，也不接受前导零。
	// 理由：调用方实际的来源只有两种 —— JSON 数字，或 profile 接口返回的
	// 数字串；“+4”、“007”这种写法前端发不出来，能收它就是在替调用方
	// 猜意图，而且会让同一个 id 出现多种等价写法（"007" 会解析成 7，
	// 然后在下一层报“配置 #7 不存在”——对一个合法 id 报错，最难查）。
	// 字符串和数字分开判：
	//   - 字符串是「写法」，只收规范十进制（无符号、无前导零）；
	//   - JSON 数字是「值」，-1 这种解出来交给上层报「必须≥1」。
	// 混在一句话里会让调用方去查格式，实际是值越界，白查一轮。
	if quoted {
		if len(raw) > 0 && (raw[0] == '-' || raw[0] == '+') {
			return fmt.Errorf("id 字符串不能带符号（收到 %q），负数直接用 JSON 数字", raw)
		}
		if !isCanonicalDigits(raw) {
			return fmt.Errorf("id 必须是十进制数字串（无符号、无前导零），收到 %q", raw)
		}
	}
	// 未加引号的数字走这里（字符串已在上面的规范检查里挡掉）。
	if !quoted {
		if v, isFloat := jsonNumberInt64(b); isFloat {
			*f = flexInt64(v)
			return nil
		} else if isFloatErr(b) {
			return fmt.Errorf("id 必须是整数，收到 %q", raw)
		}
		return fmt.Errorf("id %q 超出 int64 范围", raw)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		// 走到这里只剩越界（位数超过 int64）。单独说清楚，
		// 否则调用方看不出是格式问题还是数值太大。
		return fmt.Errorf("id %q 超出 int64 范围", raw)
	}
	*f = flexInt64(v)
	return nil
}

// isCanonicalDigits 判断是否是「规范十进制」：全 ASCII 数字、无符号、
// 无前导零（"0" 本身除外）。
//
// 不用 strconv 判：它会把 "+4" 当合法；单纯"全数字"又会放过 "007"，
// 而 "007" 解析成 7 后会在下一层报「配置 #7 不存在」—— 对一个合法 id
// 报错，属于最难查的错法。
func isCanonicalDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return false
	}
	return true
}

// flexInt64Ptr 把可选的宽松 id 还原成业务层用的 *int64。
//
// v==0 一律返回 nil：profile id 从 1 开始，0 不是合法 id；而它恰好是
// “字段存在但空串”（前端清空下拉框发 ""）解码后的值。若不在这里并掉，
// 入口会把 [0] 当成真的 profile 链去校验，报「配置不存在」——把一次
// 空选择变成了 400。
func flexInt64Ptr(in *flexInt64) *int64 {
	if in == nil || int64(*in) == 0 {
		return nil
	}
	v := int64(*in)
	return &v
}

// flexInt64SliceJSON 给「id 数组」字段用，替代直接用 []flexInt64。
// 直接写 []flexInt64 时，传个裸值或不合法元素的报错会是：
//
//	json: cannot unmarshal string into Go struct field createTaskReq.
//	llm_profile_ids of type []server.flexInt64
//
// 把内部类型名和包名泄给调用方，且不说是第几项出错。这里自己转，
// 把「必须是数组」「第 N 项错什么」说成人话。
type flexInt64SliceJSON []flexInt64

func (s *flexInt64SliceJSON) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "null" {
		*s = nil
		return nil
	}
	if raw == "" || raw[0] != '[' {
		return fmt.Errorf("必须是 id 数组，如 [1,2]（单个 id 用 llm_profile_id 字段）")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(b, &items); err != nil {
		return fmt.Errorf("id 数组格式错误: %v", err)
	}
	out := make([]flexInt64, 0, len(items))
	for i, item := range items {
		var v flexInt64
		if err := json.Unmarshal(item, &v); err != nil {
			return fmt.Errorf("id 数组第 %d 项: %v", i+1, err)
		}
		out = append(out, v)
	}
	*s = out
	return nil
}

// flexInt64Slice 把宽松 id 数组还原成 []int64。
// nil 输入返回 nil（不是空切片），保持「字段缺省」与「显式空数组」的区别。
// 数组里的 0（“""” 解码后的值）一律丢掉，理由同 flexInt64Ptr。
func flexInt64Slice(in []flexInt64) []int64 {
	if in == nil {
		return nil
	}
	out := make([]int64, 0, len(in))
	for _, v := range in {
		if int64(v) != 0 {
			out = append(out, int64(v))
		}
	}
	return out
}

// jsonNumberInt64 解未加引号的 JSON 数字，只要整数。
// 第二个返回值表示"解成功"；解失败时用 isFloatErr 区分是格式还是范围。
//
// 为什么不用 strconv.ParseInt 直接判：它会把 "1.5" 报成"超出范围"，
// 把一个格式问题说成大小问题（线上就是这么误导的）。这里先看有没有
// 小数点和指数，有就是格式问题，没有才谈范围。
func jsonNumberInt64(b []byte) (int64, bool) {
	s := string(b)
	if strings.ContainsAny(s, ".eE") {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// isFloatErr 报告未加引号的数字里带小数点/指数（格式问题，不是越界）。
func isFloatErr(b []byte) bool {
	return strings.ContainsAny(string(b), ".eE")
}
