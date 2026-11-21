package main

// 趣味激励接口：我的积分/奖章、排行榜、小游戏开局与交卷。
// 学习行为加分走 awardAndNotify（各业务 handler 内挂钩），WS 推 gamify 事件给前端弹提示。

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
)

// gamifyPush WS 推送体（serverMsg.Gamify）
type gamifyPush struct {
	Points int        `json:"points"`
	Reason string     `json:"reason,omitempty"`
	Badges []BadgeDef `json:"badges,omitempty"`
}

var gameModeLabels = map[string]string{"quiz": "知识闯关", "words": "单词消消乐"}

// awardAndNotify 业务挂钩统一入口：加分 → 评奖章 → WS 推送。失败只记日志，不影响主业务。
func (a *API) awardAndNotify(userID int64, delta int, reason, note string, refID int64) {
	got, err := a.db.awardPoints(userID, delta, reason, refID, note)
	if err != nil {
		log.Printf("[积分] 加分失败 user=%d reason=%s: %v", userID, reason, err)
		return
	}
	if got == 0 {
		return
	}
	badges := a.db.checkBadges(userID)
	a.pushGamify(userID, got, pointReasonLabels[reason], badges)
}

func (a *API) pushGamify(userID int64, points int, reason string, badges []BadgeDef) {
	p := &gamifyPush{Points: points, Reason: reason, Badges: badges}
	if a.hub != nil && a.hub.sendTo(userID, serverMsg{Type: "gamify", Gamify: p}) {
		return
	}
	// 离线（如登录加分时 WS 还没连上）：暂存，WS 上线时补推
	a.gmMu.Lock()
	if a.gmPending == nil {
		a.gmPending = map[int64][]*gamifyPush{}
	}
	if q := a.gmPending[userID]; len(q) < 5 {
		a.gmPending[userID] = append(q, p)
	}
	a.gmMu.Unlock()
}

// flushGamify WS 连接建立时补推离线期间的积分/奖章变动（Hub.add 调用）
func (a *API) flushGamify(userID int64) {
	a.gmMu.Lock()
	q := a.gmPending[userID]
	delete(a.gmPending, userID)
	a.gmMu.Unlock()
	for _, p := range q {
		a.hub.sendTo(userID, serverMsg{Type: "gamify", Gamify: p})
	}
}

// handleGamifyMe GET /api/gamify/me
func (a *API) handleGamifyMe(w http.ResponseWriter, r *http.Request, u *User) {
	points := a.db.PointsOf(u.ID)
	earned := a.db.badgesOf(u.ID)
	earnedCodes := map[string]bool{}
	for _, b := range earned {
		earnedCodes[b.Code] = true
	}
	locked := []BadgeDef{}
	for _, d := range badgeDefs {
		if !earnedCodes[d.Code] {
			locked = append(locked, d)
		}
	}
	type logItem struct {
		Delta     int    `json:"delta"`
		Reason    string `json:"reason"`
		Label     string `json:"label"`
		Note      string `json:"note,omitempty"`
		CreatedAt string `json:"created_at"`
	}
	recent := []logItem{}
	rows, err := a.db.db.Query(`SELECT delta, reason, note, created_at FROM point_logs WHERE user_id=? ORDER BY id DESC LIMIT 12`, u.ID)
	if err == nil {
		for rows.Next() {
			var it logItem
			if rows.Scan(&it.Delta, &it.Reason, &it.Note, &it.CreatedAt) == nil {
				it.Label = pointReasonLabels[it.Reason]
				recent = append(recent, it)
			}
		}
		rows.Close()
	}
	rank := 0
	if board, err := a.db.leaderboard("all"); err == nil {
		for i, row := range board {
			if row.UserID == u.ID {
				rank = i + 1
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"points":       points,
		"title":        pointTitle(points),
		"streak":       a.db.pointStreak(u.ID),
		"today_points": a.db.pointsToday(u.ID),
		"rank":         rank,
		"games_played": a.db.gamesPlayed(u.ID),
		"quiz_subjects": quizSubjects(),
		"badges":       earned,
		"locked":       locked,
		"recent":       recent,
	})
}

// handleGamifyLeaderboard GET /api/gamify/leaderboard?scope=all|week
func (a *API) handleGamifyLeaderboard(w http.ResponseWriter, r *http.Request, u *User) {
	scope := r.URL.Query().Get("scope")
	if scope != "week" {
		scope = "all"
	}
	board, err := a.db.leaderboard(scope)
	if err != nil {
		writeErr(w, 500, "查询排行榜失败")
		return
	}
	myRank := 0
	for i, row := range board {
		if row.UserID == u.ID {
			myRank = i + 1
			break
		}
	}
	top := board
	if len(top) > 20 {
		top = top[:20]
	}
	writeJSON(w, http.StatusOK, map[string]any{"scope": scope, "rows": top, "my_rank": myRank})
}

// ---------------- 小游戏 ----------------

// handleGameStart POST /api/gamify/game/start {mode:"quiz"|"words", subject?}
func (a *API) handleGameStart(w http.ResponseWriter, r *http.Request, u *User) {
	var req struct {
		Mode    string `json:"mode"`
		Subject string `json:"subject"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "参数错误")
		return
	}
	subject := strings.ToLower(strings.TrimSpace(req.Subject))
	if subject != "" && !practiceSubjects[subject] {
		writeErr(w, 400, "科目无效")
		return
	}
	token := newGameToken()
	if token == "" {
		writeErr(w, 500, "开局失败，请重试")
		return
	}
	switch req.Mode {
	case "quiz":
		items := gameQuizQuestions(subject, gameQuizCount)
		if len(items) < 3 {
			writeErr(w, 400, "该科目可用的选择/判断题不足 3 道，换个科目试试")
			return
		}
		putGameSession(token, &gameSession{userID: u.ID, mode: "quiz", items: items, created: time.Now()})
		qs := make([]map[string]any, 0, len(items))
		for i, it := range items {
			q := map[string]any{"idx": i, "type": it.q.Type, "stem": it.q.Stem}
			if it.q.Type == "choice" {
				q["options"] = it.q.Options
			}
			qs = append(qs, q)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"session": token, "mode": "quiz", "time_limit": gameQuizTime, "questions": qs,
		})
	case "words":
		items := gameWords(gameWordCount)
		if len(items) < 4 {
			writeErr(w, 400, "可用单词不足 4 个，无法开局")
			return
		}
		putGameSession(token, &gameSession{userID: u.ID, mode: "words", items: items, created: time.Now()})
		pairs := make([]map[string]any, 0, len(items))
		for _, it := range items {
			pairs = append(pairs, map[string]any{"id": it.wordID, "word": it.word, "meaning": it.meaning})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"session": token, "mode": "words", "time_limit": gameWordTime, "pairs": pairs,
		})
	default:
		writeErr(w, 400, "未知游戏模式")
	}
}

// handleGameFinish POST /api/gamify/game/finish
// quiz: {session, answers:[{idx,answer}], elapsed_sec}
// words: {session, matches:[{id,meaning}], elapsed_sec}
func (a *API) handleGameFinish(w http.ResponseWriter, r *http.Request, u *User) {
	var req struct {
		Session string `json:"session"`
		Answers []struct {
			Idx    int    `json:"idx"`
			Answer string `json:"answer"`
		} `json:"answers"`
		Matches []struct {
			ID      int64  `json:"id"`
			Meaning string `json:"meaning"`
		} `json:"matches"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Session) == "" {
		writeErr(w, 400, "参数错误")
		return
	}
	gs := takeGameSession(req.Session, u.ID)
	if gs == nil {
		writeErr(w, 400, "游戏会话不存在或已过期，请重新开局")
		return
	}
	// 计时以服务端开局时间为准，客户端自报时长不可信（防脚本伪造速度奖）
	elapsed := int(time.Since(gs.created).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	var score, correct, total int
	review := []map[string]any{}
	switch gs.mode {
	case "quiz":
		answers := map[int]string{}
		for _, ans := range req.Answers {
			if ans.Idx >= 0 && ans.Idx < len(gs.items) {
				answers[ans.Idx] = trimText(ans.Answer, 200)
			}
		}
		total = len(gs.items)
		for i, it := range gs.items {
			ans := answers[i]
			ok := AnswerCorrect(&it.q, ans)
			if ok {
				correct++
				score += 10
			}
			review = append(review, map[string]any{
				"idx": i, "stem": it.q.Stem, "type": it.q.Type, "options": it.q.Options,
				"answer": ans, "correct": ok, "right_answer": it.q.Answer, "analysis": it.q.Analysis,
			})
		}
	case "words":
		total = len(gs.items)
		want := map[int64]string{}
		for _, it := range gs.items {
			want[it.wordID] = it.meaning
		}
		seen := map[int64]bool{}
		for _, m := range req.Matches {
			right, ok := want[m.ID]
			if !ok || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			if strings.TrimSpace(m.Meaning) == right {
				correct++
			}
		}
		// 配对答案前端可见（拼眼力/手速），5 秒内「全对」不可能为人操作，零分防脚本
		if elapsed >= 5 {
			score = correct * 12
			if correct == total {
				if elapsed <= 45 {
					score += 10
				} else if elapsed <= 90 {
					score += 5
				}
			}
			if score > 100 {
				score = 100
			}
		}
		for _, it := range gs.items {
			review = append(review, map[string]any{"id": it.wordID, "word": it.word, "meaning": it.meaning, "correct": seen[it.wordID]})
		}
	}
	sid, err := a.db.recordGame(u.ID, gs.mode, score, correct, total, elapsed)
	if err != nil {
		writeErr(w, 500, "记录游戏结果失败")
		return
	}
	points := 0
	newBadges := []BadgeDef{}
	if u.Role == "student" {
		got, err := a.db.awardPoints(u.ID, gameScoreToPoints(score), "game", sid, gameModeLabels[gs.mode])
		if err != nil {
			log.Printf("[积分] 游戏加分失败 user=%d: %v", u.ID, err)
		} else {
			points = got
		}
		newBadges = a.db.checkBadges(u.ID)
		if points > 0 || len(newBadges) > 0 {
			a.pushGamify(u.ID, points, pointReasonLabels["game"], newBadges)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode": gs.mode, "score": score, "correct": correct, "total": total,
		"points": points, "new_badges": newBadges, "review": review,
		"game_points_left": gameDailyPointCap - a.db.gamePointsToday(u.ID),
	})
}
