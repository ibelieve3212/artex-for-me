package server

// 这两个函数原本在上游 server/repeater.go 里，egress_probe.go 引用它们做 SSRF 防护。
// 本地没有 Repeater 子系统，但出口探测同样要挡「数字/十六进制/八进制形式的内网地址」
// （如 2130706433 = 127.0.0.1、0177.0.0.1、0x7f.0.0.1），所以在这里独立实现。

import (
	"net"
	"strconv"
	"strings"
)

// repeaterLooksNumericHost 判断主机名看起来是否是数字形式（十进制/十六进制/八进制）。
// 只看字符集合，不做语义解析；真正的判定交给 repeaterParseLegacyIPv4。
func repeaterLooksNumericHost(host string) bool {
	if host == "" || host[0] < '0' || host[0] > '9' {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		switch {
		case c == '.':
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		case c == 'x' || c == 'X':
		default:
			return false
		}
	}
	return true
}

// repeaterParseLegacyIPv4 按 inet_aton 的 1/2/3/4 段写法解析 IPv4。
// 前导 0 按八进制、0x 前缀按十六进制 —— 这些写法浏览器和 http 客户端都认，
// 但正则/字符串匹配常常漏掉，是 SSRF 绕过的经典手法。
func repeaterParseLegacyIPv4(host string) (net.IP, bool) {
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil, false
	}
	values := make([]uint64, len(parts))
	for i, part := range parts {
		if part == "" {
			return nil, false
		}
		base := 10
		digits := part
		if len(digits) > 2 && digits[0] == '0' && (digits[1] == 'x' || digits[1] == 'X') {
			base, digits = 16, digits[2:]
		} else if len(digits) > 1 && digits[0] == '0' {
			base = 8
		}
		if digits == "" {
			return nil, false
		}
		value, err := strconv.ParseUint(digits, base, 32)
		if err != nil {
			return nil, false
		}
		values[i] = value
	}
	var value uint64
	switch len(values) {
	case 1:
		value = values[0]
	case 2:
		if values[0] > 0xFF || values[1] > 0xFFFFFF {
			return nil, false
		}
		value = values[0]<<24 | values[1]
	case 3:
		if values[0] > 0xFF || values[1] > 0xFF || values[2] > 0xFFFF {
			return nil, false
		}
		value = values[0]<<24 | values[1]<<16 | values[2]
	case 4:
		for _, v := range values {
			if v > 0xFF {
				return nil, false
			}
		}
		value = values[0]<<24 | values[1]<<16 | values[2]<<8 | values[3]
	}
	if value > 0xFFFFFFFF {
		return nil, false
	}
	ip := net.IPv4(byte(value>>24), byte(value>>16), byte(value>>8), byte(value))
	return ip, true
}
