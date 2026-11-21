package main

// AI 基础代理：OpenAI 兼容 chat completions 端点的服务器转发（AI_URL/AI_KEY 运行时
// 环境变量，key 不进前端，与 TTS 同模式）。公开版目前用于试卷 OCR 解析（paper.go）：
// 文本走 aiChat，照片走 aiVision（视觉模型名 AI_VISION_MODEL，留空用 AI_MODEL）。
// 每用户每日限额防刷；AI_URL 默认拒绝本地/内网地址（自托管 Ollama/vLLM 等设
// AI_ALLOW_LOCAL=1 放行）。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ---------------- 端点校验（防 SSRF） ----------------

// aiCheckURL 校验 AI_URL：仅 http/https；默认拒绝本地/环回/私有/保留地址
func aiCheckURL(cfg *Config) error {
	u, err := url.Parse(cfg.AIURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("AI_URL 仅支持 http/https 地址")
	}
	if !cfg.AIAllowLocal && aiHostPrivate(u.Hostname()) {
		return fmt.Errorf("AI_URL 指向本地/内网地址被拒绝；自托管端点请设置 AI_ALLOW_LOCAL=1")
	}
	return nil
}

func aiHostPrivate(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false // 域名交由运营者自行把关，只拦显式本地/内网 IP
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsLinkLocalMulticast()
}

// ---------------- 每用户每日限额 ----------------

const aiDailyLimit = 30

var aiUsage = struct {
	sync.Mutex
	m map[int64]map[string]int
}{m: map[int64]map[string]int{}}

func aiAllow(userID int64) bool {
	aiUsage.Lock()
	defer aiUsage.Unlock()
	day := time.Now().Format("2006-01-02")
	d := aiUsage.m[userID]
	if d == nil {
		d = map[string]int{}
		aiUsage.m[userID] = d
	}
	for k := range d {
		if k != day {
			delete(d, k) // 只保留当天
		}
	}
	if d[day] >= aiDailyLimit {
		return false
	}
	d[day]++
	return true
}

// ---------------- LLM 调用 ----------------

// aiChat 调 OpenAI 兼容 chat completions，返回回复文本
func (a *API) aiChat(system, user string) (string, error) {
	cfg := a.cfg
	if cfg == nil || cfg.AIURL == "" {
		return "", fmt.Errorf("AI 未配置（请设置 AI_URL 环境变量）")
	}
	if err := aiCheckURL(cfg); err != nil {
		return "", err
	}
	payload, _ := json.Marshal(map[string]any{
		"model": cfg.AIModel,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0.2,
	})
	return a.aiPost(payload, 90*time.Second, 2<<20)
}

// aiVision 调视觉模型识别图片（OpenAI 兼容 image_url 格式，base64 data URL）。
// 模型名取 AI_VISION_MODEL，未配置回落 AIModel；key 同样不进前端。
func (a *API) aiVision(system, user string, images [][]byte, mimes []string) (string, error) {
	cfg := a.cfg
	if cfg == nil || cfg.AIURL == "" {
		return "", fmt.Errorf("AI 未配置（请设置 AI_URL 环境变量）")
	}
	if err := aiCheckURL(cfg); err != nil {
		return "", err
	}
	parts := []map[string]any{{"type": "text", "text": user}}
	for i, img := range images {
		mime := "image/jpeg"
		if i < len(mimes) && mimes[i] != "" {
			mime = mimes[i]
		}
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]string{"url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img)},
		})
	}
	model := cfg.AIModel
	if cfg.AIVisionModel != "" {
		model = cfg.AIVisionModel
	}
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]any{
			{"role": "system", "content": system},
			{"role": "user", "content": parts},
		},
		"temperature": 0.1,
	})
	return a.aiPost(payload, 120*time.Second, 4<<20)
}

// aiPost 发送请求并抽取回复文本（文本/视觉共用；视觉响应更大、超时更长）
func (a *API) aiPost(payload []byte, timeout time.Duration, maxResp int64) (string, error) {
	cfg := a.cfg
	req, err := http.NewRequest(http.MethodPost, cfg.AIURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.AIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.AIKey)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("AI 端点请求失败: %v", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResp))
	if err != nil {
		return "", fmt.Errorf("AI 响应读取失败")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("AI 端点返回 %d: %s", resp.StatusCode, truncate(string(data), 300))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &out); err != nil || len(out.Choices) == 0 {
		return "", fmt.Errorf("AI 响应格式异常: %s", truncate(string(data), 300))
	}
	return out.Choices[0].Message.Content, nil
}

// aiExtractJSON 从 LLM 回复里宽松提取 JSON（容忍 ``` 包裹与前后闲话）
func aiExtractJSON(s string) ([]byte, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	if json.Valid([]byte(s)) {
		return []byte(s), true
	}
	i := strings.IndexAny(s, "[{")
	j := strings.LastIndexAny(s, "]}")
	if i >= 0 && j > i {
		cand := s[i : j+1]
		if json.Valid([]byte(cand)) {
			return []byte(cand), true
		}
	}
	return nil, false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
