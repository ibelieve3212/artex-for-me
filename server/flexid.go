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
// 解析，首尾空白忽略，空串视为未指定（等价于字段缺省）。
type flexInt64 int64

// UnmarshalJSON 实现「数字 / 字符串」双收。
// 注意：字段声明成 *flexInt64 时，JSON null 会被 encoding/json 直接置成 nil
// 指针，不会走到这里 —— 三态（缺省 / null / 有值）的语义因此保持不变。
func (f *flexInt64) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		raw = strings.TrimSpace(s)
		if raw == "" { // 空串当未指定，不要报 400 打断整个请求
			return nil
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("id 必须是整数或整数字符串，收到 %q", raw)
	}
	*f = flexInt64(v)
	return nil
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
