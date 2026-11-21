package main

// 英语口语跟读：HTTP 接口
//
//   - GET  /api/speaking/status                登录用户：查服务端是否具备自动评分能力
//   - POST /api/practices/{id}/speaking/score  学员：对一段已上传的录音即时评分
//
// 目标文本一律取数据库里的题干，不信任前端传入的文本；录音 key 必须属于
// 「本练习 + 本学员」，并且存储里真实存在，否则拒绝。

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 口语评分的请求侧约束
const (
	speakRatePerSec = 0.5
	// speakRateBurst 按「一份 20 题的口语练习连点评分」留量：真正的 CPU 保护
	// 来自评分并发闸（SPEAKING_CONCURRENCY）和单次超时，这里只挡恶意刷。
	speakRateBurst    = 20
	speakSubmitBudget = 45 * time.Second // 交卷时补评的总预算
	// speakPassScore 算「读对了」的及格线：交卷时决定这题是否计入答对
	//（错题本不收口语题，这里只影响学员端的高亮）
	speakPassScore = 60.0
)

// handleSpeakingStatus 前端据此决定口语题是「自动评分」还是「交给老师批改」
func (a *API) handleSpeakingStatus(w http.ResponseWriter, r *http.Request, u *User) {
	conf := a.speakSettings()
	model := conf.ModelName
	if model == "" {
		model = "tiny.en"
	}
	out := map[string]any{
		"enabled":     conf.Enabled,
		"provider":    "whisper_cli",
		"model":       model,
		"max_seconds": conf.MaxSec,
		"threads":     conf.Threads,
		"pass_score":  speakPassScore,
	}
	if u.Role == "student" {
		// 学员只需要知道「有没有自动评分」；缺哪个可执行文件是部署问题，不甩给学员
		if !conf.Enabled {
			out["reason"] = "服务端未开启口语自动评分，本题将由老师人工批改"
		}
	} else {
		out["reason"] = conf.Reason
	}
	writeJSON(w, http.StatusOK, out)
}

// validSpeakingFileKey 校验录音 key：属于本练习 + 本学员 + 音频类型 + 存储里存在且不过大
func (a *API) validSpeakingFileKey(ctx context.Context, key string, practiceID, studentID int64) (string, string) {
	if key == "" {
		return "", "缺少录音文件"
	}
	pid, uid, _, ok := practiceFileKeyParts(key)
	if !ok || pid != practiceID || uid != studentID {
		return "", "录音无效"
	}
	if practiceFileKind(key) != "audio" {
		return "", "录音格式不支持"
	}
	size, err := a.stg().Stat(ctx, key)
	if err != nil || size <= 0 {
		return "", "录音不存在或已失效"
	}
	if size > speakMaxAudioBytes {
		return "", "录音文件过大"
	}
	return key, ""
}

// ungradedSpeaking 交给老师批改的占位结果（不会写进 speaking_scores）
func ungradedSpeaking(target, key, reason string) *SpeakingScore {
	return &SpeakingScore{
		Target: trimText(target, 500), FileKey: key,
		Recognized: false, Graded: false, Message: reason,
	}
}

// settleSpeaking 交卷时确定一道口语题的分数：
// 优先用已有评分；没有且在预算内、ASR 可用时同步补评一次；否则退化为「由老师批改」。
func (a *API) settleSpeaking(ctx context.Context, practiceID, studentID, questionID int64, target, key string, budget time.Time) *SpeakingScore {
	if key == "" {
		return ungradedSpeaking(target, "", "没有录音，由老师批改")
	}
	if got, err := a.db.GetSpeakingScore(practiceID, studentID, questionID, key); err == nil && got != nil {
		if got.Recognized {
			got.Graded = true
			return got
		}
	}
	conf := a.speakSettings()
	if !conf.Enabled {
		return ungradedSpeaking(target, key, "服务端未开启自动评分，由老师批改")
	}
	runCtx := ctx
	if left := time.Until(budget); left < 3*time.Second {
		return ungradedSpeaking(target, key, "评分排队超时，由老师批改")
	} else {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithDeadline(ctx, budget)
		defer cancel()
	}
	sc, err := a.scoreSpeakingFile(runCtx, key, target)
	if err != nil {
		log.Printf("口语补评失败 practice=%d student=%d question=%d: %v", practiceID, studentID, questionID, err)
		return ungradedSpeaking(target, key, "自动评分未完成，由老师批改")
	}
	a.storeSpeakingScore(sc, practiceID, studentID, questionID, key, target)
	if !sc.Recognized {
		return ungradedSpeaking(target, key, "没有识别到有效朗读，由老师批改")
	}
	sc.Graded = true
	return sc
}

// storeSpeakingScore 补齐归属信息并落库（审计用；失败只记日志，不影响返回给学员的分数）
func (a *API) storeSpeakingScore(sc *SpeakingScore, practiceID, studentID, questionID int64, key, target string) {
	if sc == nil {
		return
	}
	sc.PracticeID = practiceID
	sc.StudentID = studentID
	sc.QuestionID = questionID
	sc.FileKey = key
	if sc.Target == "" {
		sc.Target = trimText(target, 500)
	}
	if !sc.Graded && sc.Recognized {
		sc.Graded = true
	}
	normalizeSpeakingWords(sc)
	if err := a.db.SaveSpeakingScore(sc); err != nil {
		log.Printf("口语评分保存失败 practice=%d question=%d: %v", practiceID, questionID, err)
	}
}

// handleSpeakingScore 学员录完音后即时评分
func (a *API) handleSpeakingScore(w http.ResponseWriter, r *http.Request, u *User) {
	if u.Role != "student" {
		writeErr(w, http.StatusForbidden, "只有学员可以做口语跟读")
		return
	}
	if !a.rate().allow("speak:"+strconv.FormatInt(u.ID, 10), speakRatePerSec, speakRateBurst) {
		writeErr(w, http.StatusTooManyRequests, "评分太频繁，请稍后再试")
		return
	}
	id, ok := pathID(r)
	if !ok {
		writeErr(w, 400, "无效的练习 ID")
		return
	}
	p, err := a.db.GetPractice(id)
	if err != nil {
		writeErr(w, 404, "练习不存在")
		return
	}
	if !p.Published {
		writeErr(w, http.StatusForbidden, "练习尚未发布")
		return
	}
	if p.OwnerID != 0 && p.OwnerID != u.ID {
		writeErr(w, 404, "练习不存在")
		return
	}
	enrolled, _ := a.db.IsEnrolled(p.CourseID, u.ID)
	if !enrolled {
		writeErr(w, http.StatusForbidden, "你还没有加入该课程")
		return
	}
	if p.Deadline != "" {
		if t, e := time.Parse(time.RFC3339, p.Deadline); e == nil && time.Now().After(t) {
			writeErr(w, 400, "已过截止时间，不能再提交")
			return
		}
	}
	if existing, e := a.db.GetPracticeSubmission(id, u.ID); e == nil && existing != nil {
		writeErr(w, 400, "你已提交过这份练习，不能重复评分")
		return
	}
	var req struct {
		QuestionID int64  `json:"question_id"`
		FileKey    string `json:"file_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	if req.QuestionID <= 0 {
		writeErr(w, 400, "缺少题目 ID")
		return
	}
	key, msg := a.validSpeakingFileKey(r.Context(), strings.TrimSpace(req.FileKey), id, u.ID)
	if msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	questions, err := a.db.GetQuestions(id)
	if err != nil {
		writeErr(w, 500, "查询题目失败")
		return
	}
	var q *PracticeQuestion
	for i := range questions {
		if questions[i].ID == req.QuestionID {
			q = &questions[i]
			break
		}
	}
	if q == nil {
		writeErr(w, 404, "题目不属于该练习")
		return
	}
	if q.Type != "speak" {
		writeErr(w, 400, "该题不是口语跟读题")
		return
	}
	// 口语题本身就必须录音，不沿用「允许语音提交」开关：那个开关只控制
	// 作业底部的通用语音附件。否则老师关掉通用语音后，口语跟读会被 403 卡死。
	sc, err := a.scoreSpeakingFile(r.Context(), key, q.Stem)
	if err != nil {
		switch {
		case errors.Is(err, errSpeakDisabled):
			writeErr(w, http.StatusServiceUnavailable, "服务端未开启口语自动评分，请直接交卷，由老师人工批改")
		case errors.Is(err, errSpeakTimeout):
			writeErr(w, http.StatusGatewayTimeout, "评分超时，请重试或稍后交卷")
		case errors.Is(err, errSpeakTooLong):
			// 上限由 SPEAKING_MAX_SECONDS 决定，这里不重复具体秒数，前端录音按钮已经显示
			writeErr(w, 400, "录音太长了，请录短一点再试")
		default:
			log.Printf("口语评分失败 practice=%d question=%d: %v", id, q.ID, err)
			writeErr(w, 500, "评分失败，请重试")
		}
		return
	}
	a.storeSpeakingScore(sc, id, u.ID, q.ID, key, q.Stem)
	writeJSON(w, http.StatusOK, sc)
}
