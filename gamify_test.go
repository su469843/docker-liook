package main

// 趣味激励：学习行为加分/去重、奖章评定、排行榜、小游戏判分与每日封顶

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func expectStatus(t *testing.T, resp *http.Response, code int, what string) {
	t.Helper()
	defer resp.Body.Close()
	if resp.StatusCode != code {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s：HTTP %d（期望 %d）: %s", what, resp.StatusCode, code, b)
	}
}

func mustID(t *testing.T, m map[string]any, key string) int64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("响应缺少数值字段 %s: %v", key, m)
	}
	return int64(v)
}

// gamifySetup 建老师/学员/课程并选课；返回各客户端与课程 ID
func gamifySetup(t *testing.T) (teacher, stu *http.Client, courseID int64) {
	t.Helper()
	_, h := newTestAPI(t)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	testBase = srv.URL
	admin := login(t, "admin", "admin-pass-123")
	for _, u := range []map[string]any{
		{"username": "t600", "password": "pass-123", "display_name": "趣味老师", "role": "teacher"},
		{"username": "s600", "password": "pass-123", "display_name": "小趣", "role": "student"},
	} {
		expectStatus(t, postJSON(t, admin, "/api/users", u), http.StatusOK, "管理员建号")
	}
	teacher = login(t, "t600", "pass-123")
	stu = login(t, "s600", "pass-123")
	expectStatus(t, postJSON(t, teacher, "/api/courses", map[string]any{"title": "趣味测试课"}), http.StatusOK, "建课")
	var courses []map[string]any
	getJSON(t, teacher, "/api/courses", &courses)
	courseID = mustID(t, courses[0], "id")
	invite, _ := courses[0]["invite_code"].(string)
	expectStatus(t, postJSON(t, stu, "/api/join", map[string]string{"code": invite}), http.StatusOK, "学员选课")
	return teacher, stu, courseID
}

func gamifyPoints(t *testing.T, c *http.Client) float64 {
	t.Helper()
	var me map[string]any
	getJSON(t, c, "/api/gamify/me", &me)
	return me["points"].(float64)
}

func TestGamifyPointsE2E(t *testing.T) {
	teacher, stu, courseID := gamifySetup(t)

	// 登录 +2，且拿到「初来乍到」
	if p := gamifyPoints(t, stu); p != 2 {
		t.Fatalf("登录积分应为 2，实际 %v", p)
	}
	var me map[string]any
	getJSON(t, stu, "/api/gamify/me", &me)
	badges := me["badges"].([]any)
	if len(badges) != 1 || badges[0].(map[string]any)["code"] != "first_login" {
		t.Fatalf("首登奖章不对: %v", badges)
	}

	// 交练习 +10，全对再 +10
	expectStatus(t, postJSON(t, teacher, fmt.Sprintf("/api/courses/%d/practices", courseID), map[string]any{
		"title": "趣味小测", "kind": "homework", "subject": "english", "published": true,
		"questions": []map[string]any{
			{"type": "choice", "stem": "1+1=?", "options": []string{"2", "3", "4", "5"}, "answer": "A", "score": 5},
			{"type": "judge", "stem": "地球是圆的", "answer": "true", "score": 5},
		},
	}), http.StatusCreated, "建练习")
	var plist []map[string]any
	getJSON(t, teacher, "/api/practices", &plist)
	pid := mustID(t, plist[0], "id")
	var detail map[string]any
	getJSON(t, stu, fmt.Sprintf("/api/practices/%d", pid), &detail)
	qs := detail["questions"].([]any)
	expectStatus(t, postJSON(t, stu, fmt.Sprintf("/api/practices/%d/submit", pid),
		map[string]any{"answers": []map[string]any{
			{"question_id": mustID(t, qs[0].(map[string]any), "id"), "answer": "A"},
			{"question_id": mustID(t, qs[1].(map[string]any), "id"), "answer": "true"},
		}}), http.StatusCreated, "交卷")
	if p := gamifyPoints(t, stu); p != 22 {
		t.Fatalf("满分交卷后积分应为 22，实际 %v", p)
	}
	getJSON(t, stu, "/api/gamify/me", &me)
	codes := map[string]bool{}
	for _, b := range me["badges"].([]any) {
		codes[b.(map[string]any)["code"].(string)] = true
	}
	if !codes["first_practice"] || !codes["perfect_1"] {
		t.Fatalf("练习/满分奖章缺失: %v", codes)
	}

	// 打卡 +3，当天重复打卡不加
	expectStatus(t, postJSON(t, stu, "/api/checkins",
		map[string]any{"course_id": courseID, "subject": "english", "kind": "word"}), http.StatusOK, "打卡")
	expectStatus(t, postJSON(t, stu, "/api/checkins",
		map[string]any{"course_id": courseID, "subject": "english", "kind": "word"}), http.StatusOK, "重复打卡")
	if p := gamifyPoints(t, stu); p != 25 {
		t.Fatalf("打卡后积分应为 25，实际 %v", p)
	}

	// 排行榜：学员第一，老师不上榜
	var board map[string]any
	getJSON(t, stu, "/api/gamify/leaderboard?scope=all", &board)
	rows := board["rows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["name"] != "小趣" {
		t.Fatalf("排行榜不对: %v", rows)
	}
	if board["my_rank"].(float64) != 1 {
		t.Fatalf("我的排名应为 1: %v", board)
	}
}

func TestGamifyGamesE2E(t *testing.T) {
	teacher, stu, _ := gamifySetup(t)

	// 单词消消乐：内置词表，全对 + 速度奖 → 100 分 20 积分
	// 计时以服务端开局时间为准，满分局必须真实等待 ≥5 秒
	playWords := func(wait bool) map[string]any {
		var ws map[string]any
		decode(t, postJSON(t, stu, "/api/gamify/game/start", map[string]any{"mode": "words"}), &ws)
		pairs := ws["pairs"].([]any)
		if len(pairs) != 8 {
			t.Fatalf("消消乐应发 8 对词: %v", pairs)
		}
		matches := []map[string]any{}
		for _, p := range pairs {
			pm := p.(map[string]any)
			matches = append(matches, map[string]any{"id": pm["id"], "meaning": pm["meaning"]})
		}
		if wait {
			time.Sleep(6 * time.Second)
		}
		var res map[string]any
		decode(t, postJSON(t, stu, "/api/gamify/game/finish",
			map[string]any{"session": ws["session"], "matches": matches}), &res)
		return res
	}
	wr := playWords(true)
	if wr["score"].(float64) != 100 || wr["points"].(float64) != 20 {
		t.Fatalf("消消乐满分应 100 分 20 积分: %v", wr)
	}
	if len(wr["review"].([]any)) != 8 {
		t.Fatalf("满分局也应有逐词回顾: %v", wr)
	}
	// 服务端计时 <5 秒「全对」判零分（防脚本），但回顾仍完整
	wr = playWords(false)
	if wr["score"].(float64) != 0 || len(wr["review"].([]any)) != 8 {
		t.Fatalf("超快全对应判 0 分且保留回顾: %v", wr)
	}

	// 跨用户会话拒绝：s601 拿 s600 的会话交卷
	admin := login(t, "admin", "admin-pass-123")
	expectStatus(t, postJSON(t, admin, "/api/users",
		map[string]any{"username": "s601", "password": "pass-123", "display_name": "小趣二号", "role": "student"}), http.StatusOK, "建二号学员")
	other := login(t, "s601", "pass-123")
	var ws2 map[string]any
	decode(t, postJSON(t, stu, "/api/gamify/game/start", map[string]any{"mode": "words"}), &ws2)
	expectStatus(t, postJSON(t, other, "/api/gamify/game/finish",
		map[string]any{"session": ws2["session"], "matches": []any{}}), http.StatusBadRequest, "跨用户交卷")

	// 知识闯关：内置题库发题，答案不出服务端
	var gs map[string]any
	decode(t, postJSON(t, stu, "/api/gamify/game/start", map[string]any{"mode": "quiz", "subject": "english"}), &gs)
	qs := gs["questions"].([]any)
	if len(qs) != 10 {
		t.Fatalf("闯关应发 10 题: %v", qs)
	}
	answers := []map[string]any{}
	for _, q := range qs {
		qm := q.(map[string]any)
		if _, leaked := qm["answer"]; leaked {
			t.Fatalf("开局响应泄露答案: %v", qm)
		}
		answers = append(answers, map[string]any{"idx": qm["idx"], "answer": ""})
	}
	var qr map[string]any
	decode(t, postJSON(t, stu, "/api/gamify/game/finish",
		map[string]any{"session": gs["session"], "answers": answers, "elapsed_sec": 60}), &qr)
	if qr["score"].(float64) != 0 || len(qr["review"].([]any)) != 10 {
		t.Fatalf("空答应 0 分且逐题回顾: %v", qr)
	}
	// 会话一次性：重复交卷被拒
	expectStatus(t, postJSON(t, stu, "/api/gamify/game/finish",
		map[string]any{"session": gs["session"], "answers": []any{}, "elapsed_sec": 10}), http.StatusBadRequest, "重复交卷")

	// 每日封顶 60：再玩两局满分（20+20），第四局 0 积分
	playWords(true)
	playWords(true)
	wr = playWords(true)
	if wr["points"].(float64) != 0 || wr["game_points_left"].(float64) != 0 {
		t.Fatalf("游戏积分应封顶 60: %v", wr)
	}
	if p := gamifyPoints(t, stu); p != 62 {
		t.Fatalf("总积分应为 2(登录)+60(游戏)=62，实际 %v", p)
	}

	// 老师不能玩（学员专属）
	expectStatus(t, postJSON(t, teacher, "/api/gamify/game/start", map[string]any{"mode": "quiz"}), http.StatusForbidden, "老师开局")

	var me map[string]any
	getJSON(t, stu, "/api/gamify/me", &me)
	if me["games_played"].(float64) < 5 {
		t.Fatalf("游戏局数应 ≥5: %v", me)
	}
}

func TestGamifyStoreRules(t *testing.T) {
	api, _ := newTestAPI(t)
	uid := int64(777)

	// 按 ref 去重
	if got, _ := api.db.awardPoints(uid, 10, "practice_submit", 1, "练习"); got != 10 {
		t.Fatalf("首次交卷应 +10: %d", got)
	}
	if got, _ := api.db.awardPoints(uid, 10, "practice_submit", 1, "练习"); got != 0 {
		t.Fatalf("重复交卷不应加分: %d", got)
	}
	// 按天去重
	if got, _ := api.db.awardPoints(uid, 2, "login", 0, ""); got != 2 {
		t.Fatalf("首登应 +2: %d", got)
	}
	if got, _ := api.db.awardPoints(uid, 2, "login", 0, ""); got != 0 {
		t.Fatalf("当天重复登录不应加分: %d", got)
	}
	// game 不去重，但每日封顶 60 在 awardPoints 内原子截断
	if got, _ := api.db.awardPoints(uid, 20, "game", 1, "quiz"); got != 20 {
		t.Fatalf("游戏首局应 +20: %d", got)
	}
	if got, _ := api.db.awardPoints(uid, 20, "game", 2, "quiz"); got != 20 {
		t.Fatalf("游戏第二局应再 +20: %d", got)
	}
	if got, _ := api.db.awardPoints(uid, 50, "game", 3, "quiz"); got != 20 {
		t.Fatalf("封顶余量 20 应截断为 20: %d", got)
	}
	if got, _ := api.db.awardPoints(uid, 5, "game", 4, "quiz"); got != 0 {
		t.Fatalf("封顶已满应 0: %d", got)
	}

	// 连续 3 天积分 → streak_3；补两条历史流水
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.RFC3339)
	before := time.Now().UTC().AddDate(0, 0, -2).Format(time.RFC3339)
	for _, day := range []string{yesterday, before} {
		if _, err := api.db.db.Exec(`INSERT INTO point_logs(user_id, delta, reason, ref_id, note, created_at)
			VALUES(?,?,?,?,?,?)`, uid, 2, "login", 0, "", day); err != nil {
			t.Fatal(err)
		}
	}
	if n := api.db.pointStreak(uid); n != 3 {
		t.Fatalf("连续天数应为 3: %d", n)
	}
	badges := api.db.checkBadges(uid)
	codes := map[string]bool{}
	for _, b := range badges {
		codes[b.Code] = true
	}
	if !codes["first_login"] || !codes["streak_3"] {
		t.Fatalf("应评出首登与三日坚持奖章: %v", codes)
	}
	if again := api.db.checkBadges(uid); len(again) != 0 {
		t.Fatalf("奖章不应重复发放: %v", again)
	}
}
