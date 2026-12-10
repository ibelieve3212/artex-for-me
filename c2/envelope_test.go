package c2

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func testKey(t *testing.T) *Envelope {
	t.Helper()
	env, err := ParseKey(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestEnvelopeGCMRoundTrip(t *testing.T) {
	env := testKey(t)
	enc, err := env.SealGCM([]byte("hello 世界"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := env.OpenGCM(enc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello 世界" {
		t.Fatalf("got %q", got)
	}
	if _, err := env.OpenGCM(enc[:len(enc)-4] + "AAAA"); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
}

func TestEnvelopeCBCHMACRoundTrip(t *testing.T) {
	env := testKey(t)
	for _, plain := range []string{"", "a", strings.Repeat("x", 15), strings.Repeat("y", 16), "中文-多块-测试-" + strings.Repeat("z", 100)} {
		enc, err := env.SealCBC([]byte(plain))
		if err != nil {
			t.Fatal(err)
		}
		got, err := env.OpenCBC(enc)
		if err != nil {
			t.Fatalf("plain len %d: %v", len(plain), err)
		}
		if string(got) != plain {
			t.Fatalf("plain len %d: got %q", len(plain), got)
		}
	}
}

func TestEnvelopeCBCRejectsTamper(t *testing.T) {
	env := testKey(t)
	enc, _ := env.SealCBC([]byte("payload"))
	raw, _ := base64.StdEncoding.DecodeString(enc)
	raw[len(raw)-40] ^= 0x01 // 改密文块
	if _, err := env.OpenCBC(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("tampered ciphertext must fail HMAC")
	}
}

func TestEnvelopeAutoFallsBack(t *testing.T) {
	env := testKey(t)
	enc, mode, err := env.Seal([]byte("auto"), EnvelopeCBCHMAC)
	if err != nil || mode != EnvelopeCBCHMAC {
		t.Fatalf("seal cbc: %v %s", err, mode)
	}
	got, err := env.Open(enc, EnvelopeAuto)
	if err != nil || string(got) != "auto" {
		t.Fatalf("open auto: %q %v", got, err)
	}
	enc, _, _ = env.Seal([]byte("gcm-mode"), EnvelopeGCM)
	if got, err := env.Open(enc, EnvelopeAuto); err != nil || string(got) != "gcm-mode" {
		t.Fatalf("open gcm: %q %v", got, err)
	}
}

func TestTokenEqual(t *testing.T) {
	if !TokenEqual("abc", "abc") {
		t.Fatal("equal tokens must compare equal")
	}
	if TokenEqual("abc", "abd") || TokenEqual("abc", "abcd") {
		t.Fatal("different tokens must not compare equal")
	}
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"d":"x"}`)
	if err := WriteFrame(&buf, payload); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(&buf)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("frame: %q %v", got, err)
	}
	// 超长帧拒绝
	bad := append([]byte{0x7f, 0xff, 0xff, 0xff}, make([]byte, 8)...)
	if _, err := ReadFrame(bytes.NewReader(bad)); err == nil {
		t.Fatal("oversize frame must be rejected")
	}
}

func TestMessageRoundTrip(t *testing.T) {
	m := &Message{Type: TypeCheckin, Token: "t", Implant: &ImplantInfo{UUID: "u", Hostname: "h"}}
	raw, err := EncodeMessage(m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeMessage(raw)
	if err != nil || got.Type != TypeCheckin || got.Implant == nil || got.Implant.UUID != "u" {
		t.Fatalf("%+v %v", got, err)
	}
	if got.ServerTime == 0 {
		t.Fatal("server_time must be stamped")
	}
	var bad map[string]any
	_ = json.Unmarshal([]byte(`{"implant":{}}`), &bad)
	if _, err := DecodeMessage([]byte(`{"implant":{}}`)); err == nil {
		t.Fatal("message without type must be rejected")
	}
}

func TestTaskNeedsApproval(t *testing.T) {
	for _, tt := range []struct {
		typ  string
		want bool
	}{
		{"shell", false},
		{"sleep", false},
		{"upload", true},
		{"download", true},
		{"exit", true},
		{"UPLOAD", true},
	} {
		if got := TaskNeedsApproval(tt.typ); got != tt.want {
			t.Fatalf("%s: got %v want %v", tt.typ, got, tt.want)
		}
	}
}

// auto 模式下服务端必须用请求所用的同一信封回包：Windows PS 5.1 只能解 CBC，
// 若固定回 GCM，beacon 心跳成功但永远领不到任务（实盘踩过）。
func TestAutoReplyUsesRequestMode(t *testing.T) {
	env := testKey(t)
	for _, mode := range []string{EnvelopeGCM, EnvelopeCBCHMAC} {
		var enc string
		var err error
		if mode == EnvelopeGCM {
			enc, err = env.SealGCM([]byte("req"))
		} else {
			enc, err = env.SealCBC([]byte("req"))
		}
		if err != nil {
			t.Fatal(err)
		}
		_, used, err := env.OpenWithMode(enc, EnvelopeAuto)
		if err != nil {
			t.Fatal(err)
		}
		if used != mode {
			t.Fatalf("请求信封 %s 被识别成 %s", mode, used)
		}
		reply, _, err := env.Seal([]byte("resp"), used)
		if err != nil {
			t.Fatal(err)
		}
		// 客户端只用它自己实现的那种格式解密
		var got []byte
		if mode == EnvelopeGCM {
			got, err = env.OpenGCM(reply)
		} else {
			got, err = env.OpenCBC(reply)
		}
		if err != nil || string(got) != "resp" {
			t.Fatalf("%s 回包客户端解不开: %q %v", mode, got, err)
		}
	}
}

// 任务结果必须截断：目标机 type 大文件一次能吐几百 MB，不截断会撑爆 c2_tasks。
func TestClampResultText(t *testing.T) {
	small := "ok\n"
	if got := ClampResultText(small); got != small {
		t.Fatalf("短结果不应改动: %q", got)
	}
	big := strings.Repeat("A", MaxResultBytes+1024)
	got := ClampResultText(big)
	if len(got) <= MaxResultBytes || len(got) > MaxResultBytes+512 {
		t.Fatalf("截断后长度异常: %d", len(got))
	}
	if !strings.Contains(got, "已截断") {
		t.Fatal("截断结果缺少说明")
	}
	// UTF-8 边界：多字节字符不能被切成半个
	cn := strings.Repeat("中", MaxResultBytes/3+100)
	out := ClampResultText(cn)
	if !utf8.ValidString(out) {
		t.Fatal("截断破坏了 UTF-8 编码")
	}
}
