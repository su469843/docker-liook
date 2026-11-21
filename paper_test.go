package main

// 试卷 OCR 解析：照片走视觉模型 / 文本 PDF 抽层 / 扫描 PDF 拒绝 / 权限与限额

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// 1x1 透明 PNG（http.DetectContentType 需要真实签名）
const testPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

// paperEnv 假视觉端点：记录请求体供断言，返回固定题目 JSON
func paperEnv(t *testing.T, content string) (*API, *atomic.Value) {
	t.Helper()
	var last atomic.Value
	last.Store([]byte{})
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last.Store(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"content":` + fmt.Sprintf("%q", content) + `}}]}`))
	}))
	t.Cleanup(ai.Close)
	api, h := newTestAPI(t)
	api.cfg.AIURL = ai.URL + "/v1/chat/completions"
	api.cfg.AIKey = "test-key"
	api.cfg.AIModel = "test-model"
	api.cfg.AIVisionModel = "test-vl"
	api.cfg.AIAllowLocal = true
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	testBase = srv.URL
	return api, &last
}

func resetAILimit() {
	aiUsage.Lock()
	aiUsage.m = map[int64]map[string]int{}
	aiUsage.Unlock()
}

func paperTeacher(t *testing.T) *http.Client {
	t.Helper()
	admin := login(t, "admin", "admin-pass-123")
	expectStatus(t, postJSON(t, admin, "/api/users",
		map[string]any{"username": "t700", "password": "pass-123", "display_name": "阅卷老师", "role": "teacher"}), http.StatusOK, "建老师")
	return login(t, "t700", "pass-123")
}

// paperUpload 按指定字段名上传 multipart 文件
func paperUpload(t *testing.T, c *http.Client, field, filename string, content []byte) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()
	resp, err := c.Post(testBase+"/api/paper/parse", mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// buildPDF 生成带正确 xref 偏移的最小单页 PDF；text 为空即「扫描件」（无文本层）
func buildPDF(text string) []byte {
	content := "BT ET"
	if text != "" {
		content = "BT /F1 12 Tf 50 700 Td (" + text + ") Tj ET"
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		"<< /Length " + strconv.Itoa(len(content)) + " >>\nstream\n" + content + "\nendstream",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := []int{}
	for i, o := range objs {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF", len(objs)+1, xref)
	return b.Bytes()
}

const paperDraftJSON = `[
 {"type":"选择","stem":"1. apple 的中文意思是？","options":["苹果","香蕉","猫","狗"],"answer":"A","analysis":"基础词汇","score":2,"subject":"english"},
 {"type":"judge","stem":"2. 地球绕着太阳转。","answer":"对","analysis":"","score":2,"subject":"other"},
 {"type":"choice","stem":"坏题（选项不足）","options":["只有一个"],"answer":"A"}
]`

func TestPaperParseImageE2E(t *testing.T) {
	resetAILimit()
	_, last := paperEnv(t, paperDraftJSON)
	teacher := paperTeacher(t)

	png, _ := base64.StdEncoding.DecodeString(testPNGBase64)
	var res map[string]any
	decode(t, paperUpload(t, teacher, "images", "paper.png", png), &res)
	if res["source"] != "image" {
		t.Fatalf("来源应为 image: %v", res)
	}
	qs := res["questions"].([]any)
	if len(qs) != 2 {
		t.Fatalf("应整理出 2 道有效题（坏题丢弃）: %v", qs)
	}
	q0 := qs[0].(map[string]any)
	if q0["type"] != "choice" || q0["subject"] != "english" {
		t.Fatalf("题型/科目归一不对: %v", q0)
	}
	q1 := qs[1].(map[string]any)
	if q1["type"] != "judge" || q1["answer"] != "true" {
		t.Fatalf("判断题答案应归一为 true: %v", q1)
	}

	// 请求确实带视觉模型与 base64 图片
	body := string((*last).Load().([]byte))
	if !strings.Contains(body, `"model":"test-vl"`) || !strings.Contains(body, "image_url") || !strings.Contains(body, "data:image/png;base64,") {
		t.Fatalf("视觉请求格式不对: %s", body[:min(400, len(body))])
	}
}

func TestPaperParsePDFE2E(t *testing.T) {
	resetAILimit()
	_, last := paperEnv(t, paperDraftJSON)
	teacher := paperTeacher(t)

	var res map[string]any
	decode(t, paperUpload(t, teacher, "pdf", "exam.pdf", buildPDF("1. What does apple mean? A. apple B. banana C. cat D. dog")), &res)
	if res["source"] != "pdf" || len(res["questions"].([]any)) != 2 {
		t.Fatalf("文本 PDF 解析不对: %v", res)
	}
	body := string((*last).Load().([]byte))
	if !strings.Contains(body, "What does apple mean") || strings.Contains(body, "image_url") {
		t.Fatalf("PDF 应走文本通道而非视觉: %s", body[:min(400, len(body))])
	}

	// 扫描件（无文本层）→ 明确提示拍照
	resp := paperUpload(t, teacher, "pdf", "scan.pdf", buildPDF(""))
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(b), "没有文本层") {
		t.Fatalf("扫描 PDF 应提示拍照: %d %s", resp.StatusCode, b)
	}
}

func TestPaperParseGuards(t *testing.T) {
	resetAILimit()
	api, _ := paperEnv(t, paperDraftJSON)
	teacher := paperTeacher(t)
	png, _ := base64.StdEncoding.DecodeString(testPNGBase64)

	// 学员无权
	admin := login(t, "admin", "admin-pass-123")
	expectStatus(t, postJSON(t, admin, "/api/users",
		map[string]any{"username": "s700", "password": "pass-123", "display_name": "小学员", "role": "student"}), http.StatusOK, "建学员")
	stu := login(t, "s700", "pass-123")
	expectStatus(t, paperUpload(t, stu, "images", "p.png", png), http.StatusForbidden, "学员解析")

	// 非图片内容被拒
	expectStatus(t, paperUpload(t, teacher, "images", "p.png", []byte("this is not an image")), http.StatusBadRequest, "假图片")

	// 每日限额（前面假图片已消耗 1 次，先清零再灌满）
	resetAILimit()
	var me map[string]any
	getJSON(t, teacher, "/api/me", &me)
	uid := int64(me["id"].(float64))
	for i := 0; i < aiDailyLimit; i++ {
		if !aiAllow(uid) {
			t.Fatalf("限额提前触发于第 %d 次", i)
		}
	}
	expectStatus(t, paperUpload(t, teacher, "images", "p.png", png), http.StatusTooManyRequests, "超限额")

	// 未配置 AI → 503
	api.cfg.AIURL = ""
	expectStatus(t, paperUpload(t, teacher, "images", "p.png", png), http.StatusServiceUnavailable, "未配置")
}

func TestPaperDraftParse(t *testing.T) {
	// markdown 包裹 + 前后闲话也能提取
	items, err := paperDraftFromLLM("好的，整理如下：\n```json\n" + paperDraftJSON + "\n```\n希望有帮助")
	if err != nil || len(items) != 2 {
		t.Fatalf("宽松提取失败: %v %v", items, err)
	}
	if _, err := paperDraftFromLLM("完全不是 JSON"); err == nil {
		t.Fatal("非 JSON 应报错")
	}
	if _, err := paperDraftFromLLM(`[{"type":"choice","stem":"x","options":["only"],"answer":"A"}]`); err == nil {
		t.Fatal("全部无效题应报错")
	}
}
