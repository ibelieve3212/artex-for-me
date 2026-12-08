// credentials_test.go 钉住凭据台账的三件事：
//   1. 运行时注入 —— seed 进 tools 表不等于 agent 能调（会话族踩过这个坑）；
//   2. 落库加密 —— DB 里的 secret 绝不能是明文；
//   3. 密钥域分离 —— 改过 jwtKey 后旧密文必须解不出来，且标记成 secret_error，
//      不能静默返回空串让 agent 当有效凭据去试。
package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

func newCredServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("test postgres not configured")
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}}}
	s.jwtKey = []byte("test-jwt-key-for-credential-encryption-01")
	t.Cleanup(func() {
		cancel()
		_, _ = pg.Exec(`DELETE FROM credentials WHERE source LIKE '%t-cred-%'`)
	})
	s.initCredentials()
	return s, ctx
}

// TestCredentialToolsInjectedIntoHostTools 让「工具在表里但模型调不到」不可能再发生。
func TestCredentialToolsInjectedIntoHostTools(t *testing.T) {
	s, _ := newCredServer(t)
	if s.credStore == nil {
		t.Fatal("凭据落库层未初始化")
	}
	have := map[string]bool{}
	tools, _ := s.hostTools()
	for _, tool := range tools {
		have[tool.Name()] = true
	}
	for _, want := range []string{"add_credential", "list_credentials", "credential_reuse_plan"} {
		if !have[want] {
			t.Errorf("hostTools 里没有 %s：seed 进表了但运行时注入漏了，模型会得到 unknown tool", want)
		}
	}
}

// TestCredentialSecretEncryptedAtRest 直接看库里的 secret 列：必须是密文。
func TestCredentialSecretEncryptedAtRest(t *testing.T) {
	s, ctx := newCredServer(t)
	const plain = "P@ssw0rd-t-cred"
	id, err := s.credStore.Create(ctx, &db.CredentialRecord{
		TaskID: 1, Username: "admin", CredType: db.CredPassword,
		Secret: plain, Source: "t-cred-at-rest",
	})
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := s.m.pg.QueryRow(`SELECT secret FROM credentials WHERE id=$1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == plain {
		t.Fatal("secret 明文落库了")
	}
	if !strings.HasPrefix(stored, "gcm1:") {
		t.Fatalf("密文格式不对：%q", stored)
	}

	// 读路径要能还原明文
	got, err := s.credStore.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Secret != plain {
		t.Fatalf("解密结果不对：%q", got.Secret)
	}
}

// TestCredentialWrongKeyMarksSecretError 换密钥后必须诚实报错，不能给空串冒充成功。
func TestCredentialWrongKeyMarksSecretError(t *testing.T) {
	s, ctx := newCredServer(t)
	id, err := s.credStore.Create(ctx, &db.CredentialRecord{
		TaskID: 1, Username: "u", CredType: db.CredPassword,
		Secret: "s3cret-t-cred", Source: "t-cred-wrongkey",
	})
	if err != nil {
		t.Fatal(err)
	}

	other := db.NewCredentialStore(s.m.pg, []byte("a-completely-different-master-key-32"))
	creds, err := other.ListByTaskForDisplay(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var found *db.CredentialRecord
	for _, c := range creds {
		if c.ID == id {
			found = c
		}
	}
	if found == nil {
		t.Fatal("没读到刚登记的凭据")
	}
	if found.SecretError == "" {
		t.Fatal("换密钥后应标记 secret_error，否则空 secret 会被当有效凭据使用")
	}
	if found.Secret != "" {
		t.Fatalf("坏行不该返回明文：%q", found.Secret)
	}
}

// TestAddCredentialToolRejectsNonTaskScope 凭据必须归属任务，没有 task 上下文要拒绝。
func TestAddCredentialToolRejectsNonTaskScope(t *testing.T) {
	s, _ := newCredServer(t)
	var tool string
	for _, tl := range s.credentialTools() {
		if tl.Name() == "add_credential" {
			tool = tl.Name()
			res, err := tl.Call(context.Background(), json.RawMessage(`{
				"cred_type":"password","secret":"x","source":"t-cred-noscope"}`), nil)
			if err != nil {
				t.Fatal(err)
			}
			txt := resultText(res)
			if !res.IsError {
				t.Fatalf("无任务上下文却登记成功了：%s", txt)
			}
			if !strings.Contains(txt, "任务上下文") {
				t.Fatalf("报错信息没说清原因：%s", txt)
			}
		}
	}
	if tool == "" {
		t.Fatal("add_credential 没装配")
	}
}

// resultText 把 actool.Result 的 Content 块拼成纯文本（测试断言用）。
func resultText(res actool.Result) string {
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}
