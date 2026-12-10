// Package c2 是内置 C2 的协议与监听器运行时。
//
// 边界（与既定计划一致）：只做监听器 / 会话 / 任务 / 事件 / 文件记录与
// oneliner 生成，不做模板 + go build 交叉编译的真实 beacon。
//
// 信封：单监听器独立 32 字节密钥；两种兼容格式
//   - gcm：base64(nonce(12) || ciphertext+tag)          （AES-256-GCM，PS7/Python 可用）
//   - cbc-hmac：base64(iv(16) || ct || hmac-sha256(32))  （AES-256-CBC + encrypt-then-MAC，
//     Windows PowerShell 5.1 的 .NET Framework 没有 AesGcm，用这个）
//
// token 比较一律 crypto/subtle 恒定时间。
package c2

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	EnvelopeGCM     = "gcm"
	EnvelopeCBCHMAC = "cbc-hmac"
	EnvelopeAuto    = "auto"
)

// Envelope 是监听器的加密参数。
type Envelope struct {
	Key []byte // 32 字节原始密钥（base64 解码后）
}

// ParseKey 解析 base64 的 32 字节 AES 密钥。
func ParseKey(b64 string) (*Envelope, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("监听器密钥不是合法 base64: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("监听器密钥长度必须是 32 字节（AES-256），实际 %d", len(raw))
	}
	return &Envelope{Key: raw}, nil
}

// TokenEqual 恒定时间比较 token。
func TokenEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// SealGCM 加密成 gcm 信封（base64 文本）。
func (e *Envelope) SealGCM(plain []byte) (string, error) {
	block, err := aes.NewCipher(e.Key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, plain, nil)), nil
}

// OpenGCM 解密 gcm 信封。
func (e *Envelope) OpenGCM(enc string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, errors.New("ciphertext base64 invalid")
	}
	block, err := aes.NewCipher(e.Key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return nil, errors.New("aead open failed (key mismatch or tampered)")
	}
	return plain, nil
}

// SealCBC 加密成 cbc-hmac 信封：iv || AES-CBC(ct) || HMAC-SHA256(iv||ct)。
func (e *Envelope) SealCBC(plain []byte) (string, error) {
	encKey := hmacKey(e.Key, "enc")
	macKey := hmacKey(e.Key, "mac")
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := make([]byte, len(plain)+pad)
	copy(buf, plain)
	for i := len(plain); i < len(buf); i++ {
		buf[i] = byte(pad)
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	ct := make([]byte, len(buf))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, buf)
	mac := hmac.New(sha256.New, macKey)
	mac.Write(iv)
	mac.Write(ct)
	out := append(append(append([]byte{}, iv...), ct...), mac.Sum(nil)...)
	return base64.StdEncoding.EncodeToString(out), nil
}

// OpenCBC 解密 cbc-hmac 信封（先验 MAC 再解密）。
func (e *Envelope) OpenCBC(enc string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, errors.New("ciphertext base64 invalid")
	}
	if len(raw) < aes.BlockSize*2+sha256.Size {
		return nil, errors.New("ciphertext too short")
	}
	iv := raw[:aes.BlockSize]
	macOff := len(raw) - sha256.Size
	ct := raw[aes.BlockSize:macOff]
	gotMAC := raw[macOff:]
	macKey := hmacKey(e.Key, "mac")
	mac := hmac.New(sha256.New, macKey)
	mac.Write(iv)
	mac.Write(ct)
	if !hmac.Equal(gotMAC, mac.Sum(nil)) {
		return nil, errors.New("hmac verify failed (key mismatch or tampered)")
	}
	block, err := aes.NewCipher(hmacKey(e.Key, "enc"))
	if err != nil {
		return nil, err
	}
	if len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("ciphertext not block aligned")
	}
	buf := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(buf, ct)
	pad := int(buf[len(buf)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(buf) {
		return nil, errors.New("bad padding")
	}
	for _, b := range buf[len(buf)-pad:] {
		if int(b) != pad {
			return nil, errors.New("bad padding")
		}
	}
	return buf[:len(buf)-pad], nil
}

// Seal 按监听器配置加密。auto 对服务端出站统一用 GCM（beacon 端解密能力由
// payload 决定；入站两种都接受）。
func (e *Envelope) Seal(plain []byte, mode string) (string, string, error) {
	if mode == EnvelopeCBCHMAC {
		s, err := e.SealCBC(plain)
		return s, EnvelopeCBCHMAC, err
	}
	s, err := e.SealGCM(plain)
	return s, EnvelopeGCM, err
}

// Open 按监听器配置解密；auto 依次尝试两种格式。
func (e *Envelope) Open(enc, mode string) ([]byte, error) {
	p, _, err := e.OpenWithMode(enc, mode)
	return p, err
}

// OpenWithMode 与 Open 相同，但额外返回实际生效的信封格式。auto 模式下
// 服务端必须用【请求所用的同一格式】回包：目标 beacon 只会实现一种解密
// （Windows PS 5.1 只能 CBC，Python/PS7 可用 GCM），回错了 beacon 解不开，
// 表现为心跳成功但永远领不到任务。
func (e *Envelope) OpenWithMode(enc, mode string) ([]byte, string, error) {
	switch mode {
	case EnvelopeGCM:
		p, err := e.OpenGCM(enc)
		return p, EnvelopeGCM, err
	case EnvelopeCBCHMAC:
		p, err := e.OpenCBC(enc)
		return p, EnvelopeCBCHMAC, err
	default:
		if p, err := e.OpenGCM(enc); err == nil {
			return p, EnvelopeGCM, nil
		}
		p, err := e.OpenCBC(enc)
		return p, EnvelopeCBCHMAC, err
	}
}

func hmacKey(master []byte, label string) []byte {
	h := sha256.New()
	h.Write(master)
	h.Write([]byte(label))
	return h.Sum(nil)
}

// Frame 是 TCP 传输的单帧：4 字节 big-endian 长度 + JSON 信封。
func WriteFrame(w io.Writer, payload []byte) error {
	if len(payload) > 8<<20 {
		return errors.New("frame too large")
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func ReadFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > 8<<20 {
		return nil, errors.New("bad frame size")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
