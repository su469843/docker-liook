package main

// 试卷 OCR 解析：上传试卷照片（视觉模型识别）或文本型 PDF（抽文本层），
// LLM 整理成题目 JSON 草稿返回；老师在出题弹窗里预览编辑后并入练习题目。
// 复用 AI_URL/AI_KEY、SSRF 校验与每日限额；视觉模型名 AI_VISION_MODEL（留空用 AI_MODEL）。
// 扫描版 PDF 没有文本层，提示改用照片上传（纯 Go 不做 PDF 渲染，保持单二进制）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"

	"github.com/ledongthuc/pdf"
)

const (
	paperMaxImages     = 6
	paperImageMaxBytes = 8 << 20
	paperPDFMaxBytes   = 20 << 20
	paperMaxQuestions  = 50
)

// paperQuestion 解析出的题目草稿（字段与出题表单一致，前端可直接并入）
type paperQuestion struct {
	Type     string   `json:"type"`
	Stem     string   `json:"stem"`
	Options  []string `json:"options,omitempty"`
	Answer   string   `json:"answer"`
	Analysis string   `json:"analysis,omitempty"`
	Score    float64  `json:"score"`
	Subject  string   `json:"subject,omitempty"`
}

const paperSystemPrompt = "你是经验丰富的中小学老师，擅长把试卷题目数字化。请识别试卷（照片或文本）里的全部题目，按题号顺序整理。" +
	"只输出一个 JSON 数组（不要 markdown、不要解释），每个元素：" +
	`{"type":"choice|judge|fill|short","stem":"题干(保留原题干文字；填空题的空用____表示)","options":["选项A","选项B","选项C","选项D"(仅选择题,恰好4个,不带字母前缀)],"answer":"答案","analysis":"简要解析(没有则写空字符串)","score":分值,"subject":"english|math|chinese|other(按内容推断)"}` +
	"。选择题 answer 用 A/B/C/D；判断题 answer 用 true/false；试卷上看不到答案时根据题目知识推断答案。" +
	"完全无法辨认的题目跳过；数学公式用 $...$ LaTeX 包裹；分值看不到时按题型估（选择/判断 2-3 分，填空 3-4 分，解答 6-10 分）。"

// handlePaperParse POST /api/paper/parse（multipart：images 多张照片，或 pdf 单个文件）
func (a *API) handlePaperParse(w http.ResponseWriter, r *http.Request, u *User) {
	if a.cfg == nil || a.cfg.AIURL == "" {
		writeErr(w, http.StatusServiceUnavailable, "AI 未配置（设置 AI_URL 环境变量后可用试卷解析）")
		return
	}
	// 6 张 × 8MB + multipart 开销；限额在文件校验通过后才扣（坏文件不浪费配额）
	r.Body = http.MaxBytesReader(w, r.Body, 52<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, "上传失败：文件过大或格式无效")
		return
	}
	defer r.MultipartForm.RemoveAll()

	var content, source string
	if f, hdr, err := r.FormFile("pdf"); err == nil {
		defer f.Close()
		if !strings.HasSuffix(strings.ToLower(hdr.Filename), ".pdf") {
			writeErr(w, 400, "pdf 字段仅支持 .pdf 文件")
			return
		}
		data, err := paperReadLimit(f, paperPDFMaxBytes)
		if err != nil {
			writeErr(w, 400, "PDF 读取失败（≤20MB）")
			return
		}
		text, err := paperPDFTextSafe(data)
		if err != nil {
			writeErr(w, 400, "PDF 解析失败：文件可能已损坏或加密")
			return
		}
		if len(strings.TrimSpace(text)) < 40 {
			writeErr(w, 400, "这份 PDF 没有文本层（可能是扫描件），请改为拍照上传试卷照片")
			return
		}
		if !aiAllow(u.ID) {
			writeErr(w, http.StatusTooManyRequests, "今日 AI 使用次数已达上限（每人每天 "+strconv.Itoa(aiDailyLimit)+" 次）")
			return
		}
		source = "pdf"
		content, err = a.aiChat(paperSystemPrompt, "试卷文本如下：\n"+trimText(text, 12000))
		if err != nil {
			writeErr(w, 502, "试卷整理失败: "+err.Error())
			return
		}
	} else {
		files := r.MultipartForm.File["images"]
		if len(files) == 0 {
			writeErr(w, 400, "请上传试卷照片（images 字段，≤6 张）或 PDF（pdf 字段）")
			return
		}
		if len(files) > paperMaxImages {
			writeErr(w, 400, "一次最多上传 6 张照片")
			return
		}
		var imgs [][]byte
		var mimes []string
		for _, fh := range files {
			f, err := fh.Open()
			if err != nil {
				writeErr(w, 400, "照片读取失败")
				return
			}
			data, err := paperReadLimit(f, paperImageMaxBytes)
			f.Close()
			if err != nil {
				writeErr(w, 400, "照片过大（单张 ≤8MB）")
				return
			}
			mime := http.DetectContentType(data)
			if _, ok := imageMimeExt(mime); !ok || mime == "image/gif" {
				writeErr(w, 400, "仅支持 JPG / PNG / WebP 照片")
				return
			}
			imgs = append(imgs, data)
			mimes = append(mimes, mime)
		}
		if !aiAllow(u.ID) {
			writeErr(w, http.StatusTooManyRequests, "今日 AI 使用次数已达上限（每人每天 "+strconv.Itoa(aiDailyLimit)+" 次）")
			return
		}
		source = "image"
		var err error
		content, err = a.aiVision(paperSystemPrompt, "请识别并整理这些试卷照片里的全部题目。", imgs, mimes)
		if err != nil {
			writeErr(w, 502, "试卷识别失败: "+err.Error())
			return
		}
	}
	items, err := paperDraftFromLLM(content)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": source, "questions": items})
}

// paperReadLimit 最多读 max 字节，超出报错
func paperReadLimit(f multipart.File, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("文件过大")
	}
	return data, nil
}

// paperPDFTextSafe 包一层 recover：畸形 PDF 可能让解析库 panic，不能断连接刷栈
func paperPDFTextSafe(data []byte) (text string, err error) {
	defer func() {
		if r := recover(); r != nil {
			text, err = "", fmt.Errorf("PDF 解析异常")
		}
	}()
	return paperPDFText(data)
}

// paperPDFText 抽 PDF 文本层（最多前 30 页，试卷一般足够；单页失败不影响其他页）
func paperPDFText(data []byte) (string, error) {
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	n := r.NumPage()
	if n > 30 {
		n = 30
	}
	var b strings.Builder
	for p := 1; p <= n; p++ {
		page := r.Page(p)
		if page.V.IsNull() {
			continue
		}
		text, err := page.GetPlainText(nil)
		if err != nil {
			continue
		}
		b.WriteString(text)
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// paperTypeNormalize 题型归一：中英文常见写法 → choice | judge | fill | short
func paperTypeNormalize(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	switch {
	case v == "choice" || strings.Contains(v, "选择") || strings.Contains(v, "单选") || strings.Contains(v, "多选"):
		return "choice"
	case v == "judge" || strings.Contains(v, "判断"):
		return "judge"
	case v == "fill" || strings.Contains(v, "填空"):
		return "fill"
	case v == "short" || strings.Contains(v, "简答") || strings.Contains(v, "问答") || strings.Contains(v, "主观"):
		return "short"
	}
	return ""
}

// paperChoiceLetter 选择题答案归一成字母：已是字母直接用；写的是选项原文则反查字母
func paperChoiceLetter(answer string, options []string) string {
	a := strings.ToUpper(strings.TrimSpace(answer))
	if len(a) == 1 && a[0] >= 'A' && a[0] <= 'H' {
		return a
	}
	for i, o := range options {
		if normalizeAnswer(o) == normalizeAnswer(answer) {
			return string(rune('A' + i))
		}
	}
	return strings.TrimSpace(answer)
}

// paperJudgeAnswer 判断题答案归一：对/正确/√/T/true → true，其余 → false
func paperJudgeAnswer(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "true", "t", "y", "√":
		return "true"
	}
	if strings.Contains(v, "对") || strings.Contains(v, "正确") || strings.Contains(v, "是") {
		return "true"
	}
	return "false"
}

// paperDraftFromLLM 把 LLM 回复解析成题目草稿（题型/判断答案归一，无效题丢弃）
func paperDraftFromLLM(content string) ([]paperQuestion, error) {
	jb, ok := aiExtractJSON(content)
	if !ok {
		return nil, fmt.Errorf("AI 返回内容无法解析，请重试")
	}
	var raw []struct {
		Type     string   `json:"type"`
		Stem     string   `json:"stem"`
		Options  []string `json:"options"`
		Answer   string   `json:"answer"`
		Analysis string   `json:"analysis"`
		Score    float64  `json:"score"`
		Subject  string   `json:"subject"`
	}
	if err := json.Unmarshal(jb, &raw); err != nil {
		return nil, fmt.Errorf("AI 返回内容无法解析，请重试")
	}
	items := []paperQuestion{}
	for _, q := range raw {
		stem := strings.TrimSpace(q.Stem)
		if stem == "" {
			continue
		}
		typ := paperTypeNormalize(q.Type)
		if typ == "" {
			typ = "choice"
		}
		it := paperQuestion{
			Type: typ, Stem: trimText(stem, 4000), Options: q.Options,
			Answer: strings.TrimSpace(q.Answer), Analysis: trimText(q.Analysis, 2000), Score: q.Score,
		}
		if s := strings.ToLower(strings.TrimSpace(q.Subject)); practiceSubjects[s] {
			it.Subject = s
		}
		if it.Type == "choice" {
			opts := []string{}
			for _, o := range it.Options {
				if o = strings.TrimSpace(o); o != "" {
					opts = append(opts, o)
				}
			}
			it.Options = opts
			if len(it.Options) < 2 {
				continue
			}
			it.Answer = paperChoiceLetter(it.Answer, it.Options)
		} else {
			it.Options = nil
		}
		if it.Type == "judge" {
			it.Answer = paperJudgeAnswer(it.Answer)
		}
		if it.Score <= 0 {
			it.Score = 1
		}
		items = append(items, it)
		if len(items) >= paperMaxQuestions {
			break
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("没有识别出有效题目，请上传更清晰的照片或检查 AI 模型是否支持图片")
	}
	return items, nil
}
