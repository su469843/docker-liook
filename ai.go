package main

// AI 基础代理：OpenAI 兼容 chat completions 端点的服务器转发。端点/模型/Key 管理员可在
// 后台「AI 试卷识别」里填写（Key 用启动密钥加密入库，见 aisecret.go），也可用
// AI_URL/AI_KEY 环境变量，后台设置逐字段优先。key 只在服务端出现，不进前端。
// 公开版目前用于试卷 OCR 解析（paper.go）：文本走 aiChat，照片走 aiVision
//（视觉模型名留空用普通模型）。每用户每日限额防刷；端点默认拒绝本地/内网地址
//（自托管 Ollama/vLLM 等后台勾选或 AI_ALLOW_LOCAL=1 放行）。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ---------------- 端点校验（防 SSRF） ----------------

// aiCheckURL 校验 AI 端点：仅 http/https；默认拒绝本地/环回/私有/保留地址
func aiCheckURL(rawURL string, allowLocal bool) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("AI 地址仅支持 http/https")
	}
	if !allowLocal && aiHostPrivate(u.Hostname()) {
		return fmt.Errorf("AI 地址指向本地/内网被拒绝；自托管端点请后台勾选放行或设置 AI_ALLOW_LOCAL=1")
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

// ---------------- 生效配置解析 ----------------

// aiConf 当前生效的 AI 配置（后台设置逐字段优先，未填的回落环境变量）
type aiConf struct {
	URL        string
	Key        string
	Model      string
	Vision     string
	AllowLocal bool
}

// aiResolve 汇总后台设置与环境变量得到本次请求用的配置。
// Key 到这里才解密进内存（AES-GCM 微秒级，随用随解，明文不常驻、不落盘）。
func (a *API) aiResolve() (aiConf, error) {
	cfg := a.cfg
	var st *Settings
	if a.db != nil {
		st = a.db.GetSettings()
	}
	c := aiConf{AllowLocal: cfg != nil && cfg.AIAllowLocal}
	if st != nil {
		if st.AIURL != "" {
			c.URL = st.AIURL
		}
		if st.AIModel != "" {
			c.Model = st.AIModel
		}
		if st.AIVisionModel != "" {
			c.Vision = st.AIVisionModel
		}
		if st.AIAllowLocal {
			c.AllowLocal = true
		}
		if st.AIKeyEnc != "" {
			if k, err := aiOpen(a.aiKey, st.AIKeyEnc); err == nil {
				c.Key = k
			} else {
				log.Printf("后台 AI Key 解密失败: %v", err)
			}
		}
	}
	if cfg != nil {
		if c.URL == "" {
			c.URL = cfg.AIURL
		}
		if c.Key == "" {
			c.Key = cfg.AIKey
		}
		if c.Model == "" {
			c.Model = cfg.AIModel
		}
		if c.Vision == "" {
			c.Vision = cfg.AIVisionModel
		}
	}
	if c.URL == "" {
		return c, fmt.Errorf("AI 未配置（管理员可在后台「AI 试卷识别」里填写，或设置 AI_URL 环境变量）")
	}
	return c, nil
}

// aiEnabled AI 是否已配置（后台设置或环境变量任一）
func (a *API) aiEnabled() bool {
	_, err := a.aiResolve()
	return err == nil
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
	c, err := a.aiResolve()
	if err != nil {
		return "", err
	}
	if err := aiCheckURL(c.URL, c.AllowLocal); err != nil {
		return "", err
	}
	payload, _ := json.Marshal(map[string]any{
		"model": c.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"temperature": 0.2,
	})
	return a.aiPost(c, payload, 90*time.Second, 2<<20)
}

// aiVision 调视觉模型识别图片（OpenAI 兼容 image_url 格式，base64 data URL）。
// 模型名取后台/环境的视觉模型，未配置回落普通模型；key 同样不进前端。
func (a *API) aiVision(system, user string, images [][]byte, mimes []string) (string, error) {
	c, err := a.aiResolve()
	if err != nil {
		return "", err
	}
	if err := aiCheckURL(c.URL, c.AllowLocal); err != nil {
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
	model := c.Model
	if c.Vision != "" {
		model = c.Vision
	}
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]any{
			{"role": "system", "content": system},
			{"role": "user", "content": parts},
		},
		"temperature": 0.1,
	})
	return a.aiPost(c, payload, 120*time.Second, 4<<20)
}

// aiPost 发送请求并抽取回复文本（文本/视觉共用；视觉响应更大、超时更长）
func (a *API) aiPost(c aiConf, payload []byte, timeout time.Duration, maxResp int64) (string, error) {
	req, err := http.NewRequest(http.MethodPost, c.URL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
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
