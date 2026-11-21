package main

// 英语口语跟读：接口链路测试
//
// 本文件只覆盖「服务端未配置 ASR」的分支：权限、参数校验、录音归属检查、
// 降级到老师批改、以及已有评分结果如何计入总分。CI 机器上没有 whisper.cpp，
// 真实识别链路放在 speaking_e2e_test.go（SPEAK_E2E=1 才跑）。

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const speakTarget = "The weather forecast predicts heavy rain tomorrow"

// speakNoASR 把评分能力钉成「未配置」：PATH 换成空目录（findOnPath 既找不到
// whisper-cli 也找不到 ffmpeg），两个显式变量再指向不存在的路径。
func speakNoASR(t *testing.T, dataDir string) {
	t.Helper()
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	t.Setenv("WHISPER_CLI_PATH", filepath.Join(empty, "nope-whisper-cli"))
	t.Setenv("WHISPER_MODEL_PATH", filepath.Join(empty, "nope-model.bin"))
	if loadSpeakSettings(dataDir).Enabled {
		t.Skip("本机仍能发现 whisper 引擎，跳过「未配置」分支")
	}
}

// fakeWavBytes 一段合法的 RIFF/WAVE 头 + 16 字节静音：
// http.DetectContentType 认得出 audio/x-wav，而未配置 ASR 的用例不会真的解码它。
func fakeWavBytes() []byte {
	h := []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00" +
		"\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x10\x00\x00\x00")
	return append(h, make([]byte, 16)...)
}

// speakEnv 一份「admin + 老师 + 学员 + 课程 + 含口语题的口语练习」测试现场
type speakEnv struct {
	api       *API
	student   *http.Client
	teacher   *http.Client
	courseID  int64
	pid       int64
	qid       int64 // 第一道口语题
	choiceQID int64 // 附加的客观题（如有）
	shortQID  int64 // 附加的简答题（如有）
	stuID     int64
}

// newSpeakEnv 建现场并禁用 ASR；extra 里的题目追加在口语题之后。
func newSpeakEnv(t *testing.T, extra ...questionReq) *speakEnv {
	t.Helper()
	return buildSpeakEnv(t, true, speakTarget, extra...)
}

// buildSpeakEnv disableASR=false 时保留环境里的真实引擎配置，供 E2E 用例复用。
func buildSpeakEnv(t *testing.T, disableASR bool, target string, extra ...questionReq) *speakEnv {
	t.Helper()
	api, handler := newTestAPI(t)
	if disableASR {
		speakNoASR(t, api.cfg.DataDir)
	}
	srv := httptest.NewServer(handler)
	testBase = srv.URL
	t.Cleanup(srv.Close)

	admin := login(t, "admin", "admin-pass-123")
	decodeAs(t, postJSON(t, admin, "/api/users", map[string]any{
		"username": "sp_teacher", "password": "teach-pass-1", "display_name": "口语老师", "role": "teacher",
	}), 200, nil)
	var stu User
	decodeAs(t, postJSON(t, admin, "/api/users", map[string]any{
		"username": "sp_student", "password": "stu-pass-123", "display_name": "跟读学员", "role": "student",
	}), 200, &stu)
	teacher := login(t, "sp_teacher", "teach-pass-1")
	student := login(t, "sp_student", "stu-pass-123")

	var course Course
	decodeAs(t, postJSON(t, teacher, "/api/courses", map[string]any{"title": "英语口语课"}), 200, &course)
	decodeAs(t, postJSON(t, student, "/api/join", map[string]string{"code": course.InviteCode}), 200, nil)

	qs := []map[string]any{{"type": "speak", "stem": target, "score": 10}}
	for _, q := range extra {
		qs = append(qs, map[string]any{"type": q.Type, "stem": q.Stem, "answer": q.Answer,
			"options": q.Options, "score": q.Score})
	}
	var p Practice
	decodeAs(t, postJSON(t, teacher, "/api/courses/"+itoa(course.ID)+"/practices", map[string]any{
		"title": "Unit 1 跟读", "kind": "speaking", "subject": "english",
		"allow_voice": true, "published": true, "questions": qs,
	}), 201, &p)

	var detail struct {
		Practice  Practice           `json:"practice"`
		Questions []PracticeQuestion `json:"questions"`
	}
	decodeAs(t, speakGet(t, teacher, "/api/practices/"+itoa(p.ID)), 200, &detail)
	if detail.Practice.Kind != "speaking" || !detail.Practice.AllowVoice || len(detail.Questions) == 0 {
		t.Fatalf("练习创建结果异常: %+v / %d 题", detail.Practice, len(detail.Questions))
	}
	if detail.Questions[0].Type != "speak" || detail.Questions[0].Answer != "" {
		t.Fatalf("口语题入库异常: %+v", detail.Questions[0])
	}
	e := &speakEnv{api: api, student: student, teacher: teacher, courseID: course.ID,
		pid: p.ID, qid: detail.Questions[0].ID, stuID: stu.ID}
	for _, q := range detail.Questions {
		switch q.Type {
		case "choice":
			e.choiceQID = q.ID
		case "short":
			e.shortQID = q.ID
		}
	}
	return e
}

func speakGet(t *testing.T, c *http.Client, path string) *http.Response {
	t.Helper()
	resp, err := c.Get(testBase + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

// speakBody 读完并关闭 body，返回状态码 + 原文（便于断言文案）
func speakBody(t *testing.T, resp *http.Response) (int, string) {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

// upload 上传一段假录音（够走通链路即可），返回附件元信息
func (e *speakEnv) upload(t *testing.T) PracticeAttachment {
	t.Helper()
	return e.uploadBytes(t, "rec.wav", fakeWavBytes())
}

func (e *speakEnv) uploadBytes(t *testing.T, filename string, content []byte) PracticeAttachment {
	t.Helper()
	resp := uploadWithKind(t, e.student, "/api/practices/"+itoa(e.pid)+"/files", "audio", filename, content)
	var att PracticeAttachment
	decodeAs(t, resp, 200, &att)
	if att.Key == "" || att.Kind != "audio" {
		t.Fatalf("上传录音返回异常: %+v", att)
	}
	return att
}

// score 调即时评分接口
func (e *speakEnv) score(t *testing.T, c *http.Client, qid int64, key string) *http.Response {
	t.Helper()
	return postJSON(t, c, "/api/practices/"+itoa(e.pid)+"/speaking/score",
		map[string]any{"question_id": qid, "file_key": key})
}

func (e *speakEnv) scoreStatus(t *testing.T, c *http.Client, qid int64, key string) int {
	t.Helper()
	code, _ := speakBody(t, e.score(t, c, qid, key))
	return code
}

// submit 交卷，answers 是「题目 ID → 作答」
func (e *speakEnv) submit(t *testing.T, answers map[int64]string) (int, PracticeSubmission) {
	t.Helper()
	list := make([]map[string]any, 0, len(answers))
	for qid, ans := range answers {
		list = append(list, map[string]any{"question_id": qid, "answer": ans})
	}
	code, body := speakBody(t, postJSON(t, e.student, "/api/practices/"+itoa(e.pid)+"/submit",
		map[string]any{"answers": list}))
	var sub PracticeSubmission
	if code == 201 {
		if err := json.Unmarshal([]byte(body), &sub); err != nil {
			t.Fatalf("解析提交结果失败: %v\n%s", err, body)
		}
	}
	return code, sub
}

// saveScore 预置一条评分结果，模拟「学员已即时评分成功、之后才交卷」
func (e *speakEnv) saveScore(t *testing.T, key string, overall float64) *SpeakingScore {
	t.Helper()
	sc := sampleSpeaking(e.pid, e.stuID, e.qid, key)
	sc.Overall = overall
	if err := e.api.db.SaveSpeakingScore(sc); err != nil {
		t.Fatalf("预置口语评分: %v", err)
	}
	return sc
}

// answerOf 从提交结果里按题目 ID 取回答（answers 数组顺序不保证）
func answerOf(sub *PracticeSubmission, qid int64) QuestionAnswer {
	for _, a := range sub.Answers {
		if a.QuestionID == qid {
			return a
		}
	}
	return QuestionAnswer{}
}

// ---------------- 用例 ----------------

func TestSpeakingStatusShape(t *testing.T) {
	e := newSpeakEnv(t)

	// 学员视角：只关心「有没有自动评分」，不暴露部署细节
	var st map[string]any
	decodeAs(t, speakGet(t, e.student, "/api/speaking/status"), 200, &st)
	if st["enabled"] != false {
		t.Fatalf("测试环境应处于未配置状态: %v", st)
	}
	if st["provider"] != "whisper_cli" {
		t.Fatalf("provider 异常: %v", st)
	}
	for _, k := range []string{"model", "max_seconds", "threads", "pass_score", "reason"} {
		if _, ok := st[k]; !ok {
			t.Fatalf("status 缺少字段 %s: %v", k, st)
		}
	}
	if s, _ := st["model"].(string); s == "" {
		t.Fatalf("model 不应为空: %v", st)
	}
	reason, _ := st["reason"].(string)
	if reason == "" || !strings.Contains(reason, "老师") {
		t.Fatalf("学员看到的未启用原因应可行动: %q", reason)
	}
	raw, _ := json.Marshal(st)
	low := strings.ToLower(string(raw))
	for _, leak := range []string{"whisper-cli", "cli_path", "model_path", "ggml", "model.bin", "data/asr", "ffmpeg"} {
		if strings.Contains(low, leak) {
			t.Fatalf("学员端 status 泄露部署信息 %q: %s", leak, raw)
		}
	}

	// 老师视角：给出缺什么，方便部署排查
	var tst map[string]any
	decodeAs(t, speakGet(t, e.teacher, "/api/speaking/status"), 200, &tst)
	if tst["enabled"] != false {
		t.Fatalf("老师视角也应看到未启用: %v", tst)
	}
	if tr, _ := tst["reason"].(string); !strings.Contains(tr, "whisper-cli") {
		t.Fatalf("老师端原因应指出缺失组件: %q", tr)
	}

	// 匿名 401
	if code, _ := speakBody(t, speakGet(t, newClient(), "/api/speaking/status")); code != http.StatusUnauthorized {
		t.Fatalf("匿名访问 status 应 401，实际 %d", code)
	}
}

func TestSpeakingScoreValidation(t *testing.T) {
	e := newSpeakEnv(t, questionReq{Type: "choice", Stem: "“苹果”的英文是？",
		Options: []string{"apple", "banana"}, Answer: "A", Score: 5})
	att := e.upload(t)

	// 未配置 ASR → 503 + 学员看得懂的文案
	code, body := speakBody(t, e.score(t, e.student, e.qid, att.Key))
	if code != http.StatusServiceUnavailable {
		t.Fatalf("未配置 ASR 应 503，实际 %d: %s", code, body)
	}
	if !strings.Contains(body, "老师") {
		t.Fatalf("503 应提示改走人工批改: %s", body)
	}

	// 只有学员能评分：老师不能替学员刷分
	if code := e.scoreStatus(t, e.teacher, e.qid, att.Key); code != http.StatusForbidden {
		t.Fatalf("老师调用评分应 403，实际 %d", code)
	}
	// 参数缺失
	if code := e.scoreStatus(t, e.student, 0, att.Key); code != http.StatusBadRequest {
		t.Fatalf("缺少题目 ID 应 400，实际 %d", code)
	}
	if code := e.scoreStatus(t, e.student, e.qid, ""); code != http.StatusBadRequest {
		t.Fatalf("缺少录音应 400，实际 %d", code)
	}
	// 录音归属：他人上传目录 / 别的练习 / 非作业附件 / 路径穿越 / 图片 / 不存在的文件
	for _, bad := range []string{
		"practice/" + itoa(e.pid) + "/99999/" + strings.Repeat("a", 32) + ".webm",
		"practice/88888/" + itoa(e.stuID) + "/" + strings.Repeat("b", 32) + ".webm",
		"course/1/" + strings.Repeat("c", 32) + ".mp4",
		"../../etc/passwd",
		"practice/" + itoa(e.pid) + "/" + itoa(e.stuID) + "/" + strings.Repeat("d", 32) + ".png",
		"practice/" + itoa(e.pid) + "/" + itoa(e.stuID) + "/" + strings.Repeat("e", 32) + ".webm",
	} {
		if code := e.scoreStatus(t, e.student, e.qid, bad); code != http.StatusBadRequest {
			t.Fatalf("非法 key %q 应 400，实际 %d", bad, code)
		}
	}
	// 题目不属于该练习 → 404
	if code := e.scoreStatus(t, e.student, 987654, att.Key); code != http.StatusNotFound {
		t.Fatalf("他项题目应 404，实际 %d", code)
	}
	// 题目不是口语题 → 400
	if e.choiceQID == 0 {
		t.Fatal("混合题型练习创建失败")
	}
	if code := e.scoreStatus(t, e.student, e.choiceQID, att.Key); code != http.StatusBadRequest {
		t.Fatalf("非口语题应 400，实际 %d", code)
	}
}

func TestSpeakingSubmitWithoutASRDegradesToTeacher(t *testing.T) {
	e := newSpeakEnv(t)
	att := e.upload(t)
	code, sub := e.submit(t, map[int64]string{e.qid: att.Key})
	if code != 201 {
		t.Fatalf("交卷失败 %d", code)
	}
	if sub.Graded || sub.Status != "submitted" {
		t.Fatalf("未配置 ASR 时口语题应待批改: %+v", sub)
	}
	if sub.Total != 10 || sub.Score != 0 {
		t.Fatalf("总分/得分异常: %+v", sub)
	}
	qa := answerOf(&sub, e.qid)
	if qa.Speaking == nil {
		t.Fatalf("答案里应带 speaking 结果: %+v", sub.Answers)
	}
	sp := qa.Speaking
	if sp.Graded || sp.Recognized || sp.Overall != 0 {
		t.Fatalf("占位结果异常: %+v", sp)
	}
	if !strings.Contains(sp.Message, "老师批改") {
		t.Fatalf("占位文案异常: %q", sp.Message)
	}
	if !strings.Contains(sp.Target, "weather") || sp.FileKey != att.Key {
		t.Fatalf("占位结果缺少跟读文本或录音: %+v", sp)
	}
	if qa.Answer != att.Key {
		t.Fatalf("作答应保留录音 key: %+v", qa)
	}

	// 学员端二次读取：answers JSON 回读后 speaking 仍在
	var detail struct {
		Submission *PracticeSubmission `json:"submission"`
	}
	decodeAs(t, speakGet(t, e.student, "/api/practices/"+itoa(e.pid)), 200, &detail)
	if detail.Submission == nil || answerOf(detail.Submission, e.qid).Speaking == nil {
		t.Fatalf("回读提交丢失 speaking: %+v", detail.Submission)
	}
}

func TestSpeakingSubmitEmptyRecording(t *testing.T) {
	e := newSpeakEnv(t)
	code, sub := e.submit(t, map[int64]string{e.qid: ""})
	if code != 201 {
		t.Fatalf("没录音也应允许交卷，实际 %d", code)
	}
	if sub.Graded {
		t.Fatal("没录音时应交给老师批改")
	}
	sp := answerOf(&sub, e.qid).Speaking
	if sp == nil || sp.Graded || sp.FileKey != "" {
		t.Fatalf("缺少未批改标记: %+v", answerOf(&sub, e.qid))
	}
	if !strings.Contains(sp.Message, "没有录音") {
		t.Fatalf("文案异常: %q", sp.Message)
	}
}

func TestSpeakingSubmitRejectsBadKey(t *testing.T) {
	e := newSpeakEnv(t)
	for _, bad := range []string{
		"apple",
		"practice/99999/" + itoa(e.stuID) + "/" + strings.Repeat("f", 32) + ".webm",
		"course/1/" + strings.Repeat("g", 32) + ".mp3",
	} {
		if code, _ := e.submit(t, map[int64]string{e.qid: bad}); code != http.StatusBadRequest {
			t.Fatalf("非法口语录音 %q 应 400，实际 %d", bad, code)
		}
	}
	// 被拒的交卷不留半成品：随后合法交卷仍能成功
	if code, sub := e.submit(t, map[int64]string{e.qid: ""}); code != 201 || sub.ID == 0 {
		t.Fatalf("非法 key 拒绝后合法交卷失败: %d %+v", code, sub)
	}
}

func TestSpeakingSubmitUsesSavedScore(t *testing.T) {
	e := newSpeakEnv(t)
	att := e.upload(t)
	sc := e.saveScore(t, att.Key, 78.5)

	code, sub := e.submit(t, map[int64]string{e.qid: att.Key})
	if code != 201 {
		t.Fatalf("交卷失败 %d", code)
	}
	if !sub.Graded || sub.Status != "graded" {
		t.Fatalf("已有评分结果时交卷应直接出分: %+v", sub)
	}
	if sub.Total != 10 {
		t.Fatalf("总分异常: %+v", sub)
	}
	if want := 7.85; math.Abs(sub.Score-want) > 0.11 {
		t.Fatalf("得分应按分值比例折算，期望 %.2f 实际 %.2f", want, sub.Score)
	}
	qa := answerOf(&sub, e.qid)
	if !qa.Correct {
		t.Fatalf("78.5 分应判为答对: %+v", qa)
	}
	sp := qa.Speaking
	if sp == nil || !sp.Graded || !sp.Recognized {
		t.Fatalf("口语结果标记异常: %+v", qa)
	}
	if len(sp.Words) != len(sc.Words) || sp.Words[2].Heard != "forcast" {
		t.Fatalf("逐词反馈丢失: %+v", sp)
	}
	if sp.Message != sc.Message || sp.Model != "tiny.en" || sp.WPM <= 0 {
		t.Fatalf("detail 字段回读异常: %+v", sp)
	}
	if sp.Target != sc.Target || sp.Transcript != sc.Transcript {
		t.Fatalf("题干与识别文本回读异常: %+v", sp)
	}
}

func TestSpeakingLowScoreIsWrongButGraded(t *testing.T) {
	e := newSpeakEnv(t)
	att := e.upload(t)
	e.saveScore(t, att.Key, 32) // 读得很差，但确实识别到了

	code, sub := e.submit(t, map[int64]string{e.qid: att.Key})
	if code != 201 {
		t.Fatalf("交卷失败 %d", code)
	}
	if !sub.Graded {
		t.Fatalf("低分也应自动批改完成: %+v", sub)
	}
	qa := answerOf(&sub, e.qid)
	if qa.Correct {
		t.Fatal("32 分不应判为答对")
	}
	if want := 3.2; math.Abs(qa.Score-want) > 0.11 {
		t.Fatalf("得分应折算为 %.2f，实际 %.2f", want, qa.Score)
	}
	// 口语题不进错题本：按次评分，重练没有意义
	var groups []WrongBookGroup
	decodeAs(t, speakGet(t, e.student, "/api/wrongbook"), 200, &groups)
	for _, g := range groups {
		if g.PracticeID == e.pid {
			t.Fatalf("口语题被收进错题本: %+v", g)
		}
	}
}

func TestSpeakingSubmitMixedQuestions(t *testing.T) {
	e := newSpeakEnv(t,
		questionReq{Type: "choice", Stem: "“苹果”的英文是？", Options: []string{"apple", "banana"}, Answer: "A", Score: 5},
		questionReq{Type: "short", Stem: "朗读这段话的要点是什么？", Score: 5},
	)
	att := e.upload(t)
	sc := e.saveScore(t, att.Key, 78.5)

	code, sub := e.submit(t, map[int64]string{e.qid: att.Key, e.choiceQID: "A", e.shortQID: "注意重音"})
	if code != 201 {
		t.Fatalf("交卷失败 %d", code)
	}
	if sub.Graded || sub.Status != "submitted" {
		t.Fatalf("含简答题时整体应待批改: %+v", sub)
	}
	if sub.Total != 20 {
		t.Fatalf("总分应为三题之和: %+v", sub)
	}
	// 客观题满分 + 口语题按比例得分，简答题留 0 分等老师给
	want := 5 + round1(10*sc.Overall/100)
	if math.Abs(sub.Score-want) > 0.11 {
		t.Fatalf("得分异常，期望 %.2f 实际 %.2f", want, sub.Score)
	}
	sp := answerOf(&sub, e.qid).Speaking
	if sp == nil || !sp.Graded {
		t.Fatalf("口语题应已计分: %+v", answerOf(&sub, e.qid))
	}
	if answerOf(&sub, e.choiceQID).Speaking != nil {
		t.Fatalf("客观题不应带 speaking: %+v", answerOf(&sub, e.choiceQID))
	}
	if !answerOf(&sub, e.choiceQID).Correct || answerOf(&sub, e.choiceQID).Score != 5 {
		t.Fatalf("客观题判分异常: %+v", answerOf(&sub, e.choiceQID))
	}
	if answerOf(&sub, e.shortQID).Speaking != nil {
		t.Fatalf("简答题不应带口语结果: %+v", answerOf(&sub, e.shortQID))
	}
}

func TestBuildSpeakingQuestionValidation(t *testing.T) {
	qs, msg := buildPracticeQuestions([]questionReq{{Type: "speak", Stem: "Hello world, keep smiling", Score: 5}})
	if msg != "" || len(qs) != 1 {
		t.Fatalf("合法口语题被拒绝: %s", msg)
	}
	if qs[0].Type != "speak" || qs[0].Answer != "" {
		t.Fatalf("口语题不需要标准答案: %+v", qs[0])
	}
	if qs, msg := buildPracticeQuestions([]questionReq{{Type: "speak", Stem: "Hello world", Answer: "忽略我", Score: 5}}); msg != "" || qs[0].Answer != "" {
		t.Fatalf("口语题的多余答案应被清空: %s %+v", msg, qs[0])
	}
	// 空文本 / 纯中文 / 纯数字：无法跟读评分
	for _, bad := range []string{"   ", "今天天气很好，请跟读一遍", "12345 67890"} {
		if _, msg := buildPracticeQuestions([]questionReq{{Type: "speak", Stem: bad, Score: 5}}); msg == "" {
			t.Fatalf("非法跟读文本 %q 应被拒绝", bad)
		}
	}
	if _, msg := buildPracticeQuestions([]questionReq{{Type: "speak", Stem: strings.Repeat("a b ", 200), Score: 5}}); msg == "" {
		t.Fatal("超过 500 字符的跟读文本应被拒绝")
	}
	// 限长按字符而不是字节：中文提示 + 英文句子 485 字符合法
	if _, msg := buildPracticeQuestions([]questionReq{
		{Type: "speak", Stem: strings.Repeat("好", 480) + " hello", Score: 5}}); msg != "" {
		t.Fatalf("485 字符的跟读文本不应被拒绝: %s", msg)
	}
	if _, msg := buildPracticeQuestions([]questionReq{{Type: "speaking", Stem: "Hello", Score: 5}}); msg == "" {
		t.Fatal("未知题型应被拒绝")
	}
	if _, msg := buildPracticeQuestions([]questionReq{{Type: "speak", Stem: "Hello", Score: 0}}); msg != "" {
		t.Fatalf("口语题分值缺省应可用: %s", msg)
	}
}

func TestSpeakingPracticeKindValidation(t *testing.T) {
	e := newSpeakEnv(t)
	// speaking 类型可用（fixture 已验证），但拼错的类型仍被白名单拦住
	for _, kind := range []string{"speaking-pro", "speak", "口语"} {
		code, _ := speakBody(t, postJSON(t, e.teacher, "/api/courses/"+itoa(e.courseID)+"/practices", map[string]any{
			"title": "坏类型 " + kind, "kind": kind,
			"questions": []map[string]any{{"type": "speak", "stem": "Practice makes perfect", "score": 5}},
		}))
		if code != http.StatusBadRequest {
			t.Fatalf("非法练习类型 %q 应 400，实际 %d", kind, code)
		}
	}
	// 口语题也能挂在普通作业里
	code, _ := speakBody(t, postJSON(t, e.teacher, "/api/courses/"+itoa(e.courseID)+"/practices", map[string]any{
		"title": "混合练习", "kind": "homework", "allow_voice": true,
		"questions": []map[string]any{
			{"type": "speak", "stem": "Practice makes perfect", "score": 5},
			{"type": "fill", "stem": "What is the past tense of go?", "answer": "went", "score": 5},
		},
	}))
	if code != http.StatusCreated {
		t.Fatalf("普通作业里放口语题应允许，实际 %d", code)
	}
}

// TestSpeakTempPaths 源录音与转码产物不能同名：沙箱实测学员直接上传 .wav 时，
// 两边都叫 in.wav，ffmpeg 以「Output same as Input」退出，评分整条链路 500。
func TestSpeakTempPaths(t *testing.T) {
	dir := filepath.Join(string(filepath.Separator), "data", "tmp-speak", "s123")
	cases := []struct {
		key     string
		wantSrc string
	}{
		{"practice/1/3/abc.wav", "src.wav"},   // 网页端直接上传 wav
		{"practice/1/3/abc.webm", "src.webm"}, // MediaRecorder 默认
		{"practice/1/3/abc.M4A", "src.m4a"},   // 大写扩展名统一小写
		{"practice/1/3/abc", "src.bin"},       // 没有扩展名 → 兜底
		{"practice/1/3/abc.a", "src.bin"},     // 过短扩展名 → 兜底
		{"practice/1/3/abc.wa vx", "src.bin"}, // 非法扩展名 → 兜底，不把怪字符带进路径
	}
	for _, c := range cases {
		src, wav := speakTempPaths(dir, c.key)
		if filepath.Base(src) != c.wantSrc {
			t.Errorf("key=%q 的源文件 = %q，期望 %q", c.key, src, c.wantSrc)
		}
		if filepath.Base(wav) != "in.wav" {
			t.Errorf("key=%q 的转码产物 = %q，应为 in.wav", c.key, wav)
		}
		if src == wav {
			t.Fatalf("key=%q 时源文件与转码产物同名，ffmpeg 会拒绝写入: %s", c.key, src)
		}
		if filepath.Dir(src) != dir || filepath.Dir(wav) != dir {
			t.Errorf("key=%q 的临时文件跑出了工作目录: %s / %s", c.key, src, wav)
		}
	}
}

// TestSpeakingScoreIgnoresGenericVoiceSwitch 口语题必须录音，不能因为老师关闭
// 「允许语音提交」（那个开关只控制作业底部的通用语音附件）而无法评分。
func TestSpeakingScoreIgnoresGenericVoiceSwitch(t *testing.T) {
	e := newSpeakEnv(t) // ASR 未配置；这里只验证不会先被 403 拦住
	var p Practice
	decodeAs(t, postJSON(t, e.teacher, "/api/courses/"+itoa(e.courseID)+"/practices", map[string]any{
		"title": "口语（关闭通用语音）", "kind": "speaking", "subject": "english",
		"allow_voice": false, "published": true,
		"questions": []map[string]any{{"type": "speak", "stem": speakTarget, "score": 10}},
	}), 201, &p)
	var detail struct {
		Questions []PracticeQuestion `json:"questions"`
	}
	decodeAs(t, speakGet(t, e.teacher, "/api/practices/"+itoa(p.ID)), 200, &detail)
	if len(detail.Questions) != 1 {
		t.Fatalf("口语练习题目数量异常: %d", len(detail.Questions))
	}
	resp := uploadWithKind(t, e.student, "/api/practices/"+itoa(p.ID)+"/files", "audio", "rec.wav", fakeWavBytes())
	var att PracticeAttachment
	decodeAs(t, resp, 200, &att)
	code, body := speakBody(t, postJSON(t, e.student, "/api/practices/"+itoa(p.ID)+"/speaking/score",
		map[string]any{"question_id": detail.Questions[0].ID, "file_key": att.Key}))
	if code == http.StatusForbidden {
		t.Fatalf("关闭通用语音不应拦住口语评分: %s", body)
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("未配置 ASR 应返回 503，实际 %d: %s", code, body)
	}
}
