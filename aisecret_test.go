package main

// AI 设置静态加密与配置解析：加解密往返 / 主密钥落盘复用 / 后台逐字段优先于环境变量 /
// 密文不出接口 / 后台保存接口端到端（含 SSRF 校验）

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAISealOpenRoundTrip(t *testing.T) {
	key := loadOrCreateAIMasterKey(t.TempDir())
	ct, err := aiSeal(key, "sk-test-secret-123")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ct, "sk-test") {
		t.Fatal("密文里不应出现明文片段")
	}
	pt, err := aiOpen(key, ct)
	if err != nil || pt != "sk-test-secret-123" {
		t.Fatalf("解密往返失败: %q %v", pt, err)
	}

	// 密文被篡改 → 拒绝
	if _, err := aiOpen(key, ct[:len(ct)-4]+"AAAA"); err == nil {
		t.Fatal("篡改密文应解密失败")
	}
	// 主密钥不对 → 拒绝
	other := loadOrCreateAIMasterKey(t.TempDir())
	if _, err := aiOpen(other, ct); err == nil {
		t.Fatal("错误主密钥应解密失败")
	}
	// 空串 = 未设置 Key，原样通过
	if s, err := aiSeal(key, ""); err != nil || s != "" {
		t.Fatalf("空串应原样返回: %q %v", s, err)
	}
	if s, err := aiOpen(key, ""); err != nil || s != "" {
		t.Fatalf("空串应原样返回: %q %v", s, err)
	}
}

func TestLoadOrCreateAIMasterKey(t *testing.T) {
	dir := t.TempDir()
	k1 := loadOrCreateAIMasterKey(dir)
	if len(k1) != 32 {
		t.Fatalf("主密钥应为 32 字节，得到 %d", len(k1))
	}
	p := filepath.Join(dir, aiMasterKeyFile)
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("主密钥文件权限应为 0600: %v %v", info, err)
	}
	if k2 := loadOrCreateAIMasterKey(dir); string(k1) != string(k2) {
		t.Fatal("二次读取（模拟重启）后主密钥变了，库里的密文将解不开")
	}
	// 文件损坏 → 重新生成而不是拒绝启动
	os.WriteFile(p, []byte("garbage"), 0o600)
	if k3 := loadOrCreateAIMasterKey(dir); len(k3) != 32 {
		t.Fatal("坏文件应触发重新生成")
	}
}

func TestAIResolvePriority(t *testing.T) {
	// 环境变量兜底
	api, _ := newTestAPI(t)
	api.aiKey = loadOrCreateAIMasterKey(api.cfg.DataDir)
	api.cfg.AIURL = "https://env.example.com/v1/chat/completions"
	api.cfg.AIKey = "env-key"
	api.cfg.AIModel = "env-model"
	c, err := api.aiResolve()
	if err != nil || c.URL != "https://env.example.com/v1/chat/completions" || c.Key != "env-key" || c.Model != "env-model" {
		t.Fatalf("环境变量兜底失败: %+v %v", c, err)
	}
	if c.Vision != "" { // 视觉模型未配置时为空（aiVision 再回落普通模型）
		t.Fatalf("视觉模型应为空: %+v", c)
	}

	// 后台设置逐字段覆盖；Key 解密进内存
	st := api.db.GetSettings()
	st.AIURL = "https://console.example.com/v1/chat/completions"
	enc, err := aiSeal(api.aiKey, "console-key")
	if err != nil {
		t.Fatal(err)
	}
	st.AIKeyEnc = enc
	st.AIModel = "console-model"
	st.AIVisionModel = "console-vision"
	st.AIAllowLocal = true
	if err := api.db.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	c, err = api.aiResolve()
	if err != nil ||
		c.URL != "https://console.example.com/v1/chat/completions" ||
		c.Key != "console-key" ||
		c.Model != "console-model" ||
		c.Vision != "console-vision" ||
		!c.AllowLocal {
		t.Fatalf("后台设置应逐字段优先: %+v %v", c, err)
	}

	// 后台填了地址但没存 Key → Key 回落环境变量
	st.AIKeyEnc = ""
	if err := api.db.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	if c, err = api.aiResolve(); err != nil || c.URL != "https://console.example.com/v1/chat/completions" || c.Key != "env-key" {
		t.Fatalf("后台 Key 为空时应回落环境变量 Key: %+v %v", c, err)
	}

	// 完全未配置 → 明确报错
	api3, _ := newTestAPI(t)
	if _, err := api3.aiResolve(); err == nil {
		t.Fatal("未配置 AI 时应返回错误")
	}
	if api3.aiEnabled() {
		t.Fatal("未配置时 aiEnabled 应为 false")
	}
}

func TestSettingsAIJSONNotLeak(t *testing.T) {
	api, _ := newTestAPI(t)
	st := api.db.GetSettings()
	enc, err := aiSeal(loadOrCreateAIMasterKey(api.cfg.DataDir), "roundtrip-key")
	if err != nil {
		t.Fatal(err)
	}
	st.AIKeyEnc = enc
	if err := api.db.SaveSettings(st); err != nil {
		t.Fatal(err)
	}
	got := api.db.GetSettings()
	if !got.AIHasKey {
		t.Fatal("存了 Key 后 ai_has_key 应为 true")
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "roundtrip-key") || strings.Contains(string(b), "ai_key_enc") {
		t.Fatalf("密文不应出现在接口 JSON 里: %s", b)
	}
}

func TestUpdateSettingsAIKeyE2E(t *testing.T) {
	api, h := newTestAPI(t)
	api.aiKey = loadOrCreateAIMasterKey(api.cfg.DataDir)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	testBase = srv.URL

	admin := login(t, "admin", "admin-pass-123")

	// 内网地址应被保存接口拒绝（SSRF 规则与环境变量一致）
	expectStatus(t, putJSON(t, admin, "/api/settings", map[string]any{
		"ai_url": "http://169.254.1.1/v1/chat/completions", "ai_key": "some-key",
	}), http.StatusBadRequest, "内网 AI 地址应被拒绝")

	// 正常保存：地址 + Key
	expectStatus(t, putJSON(t, admin, "/api/settings", map[string]any{
		"ai_url": "https://console.example.com/v1/chat/completions", "ai_key": "console-key-xyz",
	}), http.StatusOK, "保存 AI 设置")

	var got map[string]any
	getJSON(t, admin, "/api/settings", &got)
	if got["ai_has_key"] != true {
		t.Fatalf("ai_has_key 应为 true: %v", got["ai_has_key"])
	}
	if _, ok := got["ai_key"]; ok {
		t.Fatal("接口不应回传 ai_key 字段")
	}
	if _, ok := got["ai_key_enc"]; ok {
		t.Fatal("接口不应回传 ai_key_enc 字段")
	}

	// 再 GET 一次设置并用它发起 AI 解析：后台 Key 应能解出并逐字段生效
	c, err := api.aiResolve()
	if err != nil || c.URL != "https://console.example.com/v1/chat/completions" || c.Key != "console-key-xyz" {
		t.Fatalf("保存后的后台配置应生效: %+v %v", c, err)
	}

	// 清除 Key
	expectStatus(t, putJSON(t, admin, "/api/settings", map[string]any{"ai_key_clear": true}), http.StatusOK, "清除 Key")
	if c, err := api.aiResolve(); err != nil || c.Key != "" {
		t.Fatalf("清除后不应再持有 Key: %+v %v", c, err)
	}
}
