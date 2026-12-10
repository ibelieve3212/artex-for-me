package server

import "errors"

// errInvalidToken 是 parseAccessToken 的失败哨兵（token 缺失/过期/验签失败统一这样报）。
var errInvalidToken = errors.New("token 无效或已过期")

// authClaimsView 是 parseAccessToken 的返回值：审计只用到 Subject（操作人），
// 没必要把完整 jwt.RegisteredClaims 暴露给调用方。
type authClaimsView struct {
	Subject string
}
