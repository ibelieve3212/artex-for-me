package server

import (
	"context"
	"fmt"
)

// webShellBinding 是「本会话绑定到哪条 WebShell」的上下文值。
//
// 为什么需要：人工在 WebShell 管理页开一个会话，是为了操作那一条马。模型如果
// 在这个会话里顺手打到别的会话（或者把 session_id 记错），后果是真实的命令
// 打到了不该打的主机上。绑定之后，任何 session_* 工具都只能操作绑定的那一条。
type webShellBinding struct {
	SessionID int64
	URL       string
}

type webShellBindKey struct{}

// webShellBindingFrom 取本 run 的绑定；未绑定返回 false。
func webShellBindingFrom(ctx context.Context) (webShellBinding, bool) {
	b, ok := ctx.Value(webShellBindKey{}).(webShellBinding)
	return b, ok
}

// withWebShellBinding 把绑定挂到 ctx 上（会话启动时由上层装配）。
func withWebShellBinding(ctx context.Context, b webShellBinding) context.Context {
	return context.WithValue(ctx, webShellBindKey{}, b)
}

// webShellGuard 是 webshell 工具的会话级门控：**只在绑定会话里收窄** ——
// 绑定了马的会话只能操作那条马；未绑定的会话保持原行为（worker/主 Agent 的
// 常规内网操作，本来就没有"这条马"的概念）。
//
// 注意这是**收窄**而不是**放行**：没有绑定上下文时返回 nil 不是"没检查"，
// 而是"这个会话没有绑定，按通用会话处理"。真实的范围判断由 sessionRoECheck
// 在连接目标前做。
func webShellGuard(ctx context.Context, sessionID int64) error {
	b, ok := webShellBindingFrom(ctx)
	if !ok {
		return nil
	}
	if sessionID != b.SessionID {
		return fmt.Errorf("本会话只绑定了 WebShell #%d（%s）；请对它操作，或到 WebShell 管理页处理别的会话", b.SessionID, b.URL)
	}
	return nil
}
