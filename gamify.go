package main

// 趣味激励：积分 / 奖章 / 知识小游戏。学习行为（登录/交练习/打卡）由服务端
// 自动加分并记流水，奖章按累计统计自动评定；小游戏答案留在服务端判分，
// 游戏积分每日封顶防刷。题目/单词来自内置题库与词表（开箱即玩）。

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	mrand "math/rand"
	"sync"
	"time"
)

// ---------------- 表结构 ----------------

func (s *Store) ensureGamifySchema() error {
	// 早期开发版曾建 user_points 缓存表（总分改由流水聚合后废弃）
	s.db.Exec(`DROP TABLE IF EXISTS user_points`)
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS point_logs(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  delta INTEGER NOT NULL,
  reason TEXT NOT NULL,
  ref_id INTEGER NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_point_logs_user ON point_logs(user_id, id);
CREATE TABLE IF NOT EXISTS user_badges(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  code TEXT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE(user_id, code)
);
CREATE TABLE IF NOT EXISTS game_sessions(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  mode TEXT NOT NULL,
  score INTEGER NOT NULL DEFAULT 0,
  correct INTEGER NOT NULL DEFAULT 0,
  total INTEGER NOT NULL DEFAULT 0,
  duration_sec INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_game_sessions_user ON game_sessions(user_id, id);`)
	return err
}

// ---------------- 积分 ----------------

var pointReasonLabels = map[string]string{
	"login":            "每日登录",
	"practice_submit":  "提交练习",
	"practice_perfect": "满分奖励",
	"checkin":          "学习打卡",
	"game":             "知识小游戏",
}

// 按 ref 去重的原因：同一练习只加一次
var pointOnceReasons = map[string]bool{
	"practice_submit": true, "practice_perfect": true,
}

// 按天去重的原因：每天只加一次；game 不去重（每日封顶由 handler 控制）
var pointDailyReasons = map[string]bool{"login": true, "checkin": true}

const gameDailyPointCap = 60 // 游戏积分每日上限（约 3 局满分）

func gamifyDay() string { return time.Now().UTC().Format("2006-01-02") }

// awardPoints 加分并记流水，返回实际加分（0 = 重复触发或游戏封顶）。
// 去重/封顶判断与插入在同一条 INSERT…SELECT 里完成（SQLite 单写者下语句级原子），
// 并发双击/双设备不会重复加分；流水即总分权威（PointsOf 聚合）。
func (s *Store) awardPoints(userID int64, delta int, reason string, refID int64, note string) (int, error) {
	if delta <= 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	const cols = `INSERT INTO point_logs(user_id, delta, reason, ref_id, note, created_at) SELECT ?,?,?,?,?,?`
	const ret = ` RETURNING delta`
	day := gamifyDay()
	var q string
	var args []any
	switch {
	case pointOnceReasons[reason]:
		q = cols + ` WHERE NOT EXISTS(SELECT 1 FROM point_logs WHERE user_id=? AND reason=? AND ref_id=?)` + ret
		args = []any{userID, delta, reason, refID, trimText(note, 120), now(), userID, reason, refID}
	case pointDailyReasons[reason]:
		q = cols + ` WHERE NOT EXISTS(SELECT 1 FROM point_logs WHERE user_id=? AND reason=? AND substr(created_at,1,10)=?)` + ret
		args = []any{userID, delta, reason, refID, trimText(note, 120), now(), userID, reason, day}
	case reason == "game":
		// 封顶余量在语句内计算并 MIN 截断：并发交卷也不会超过每日上限
		q = `INSERT INTO point_logs(user_id, delta, reason, ref_id, note, created_at)
			SELECT ?,MIN(?, ? - (SELECT COALESCE(SUM(delta),0) FROM point_logs WHERE user_id=? AND reason='game' AND substr(created_at,1,10)=?)),?,?,?,?
			WHERE (SELECT COALESCE(SUM(delta),0) FROM point_logs WHERE user_id=? AND reason='game' AND substr(created_at,1,10)=?) < ?` + ret
		args = []any{userID, delta, gameDailyPointCap, userID, day, reason, refID, trimText(note, 120), now(), userID, day, gameDailyPointCap}
	default:
		q = cols + ret
		args = []any{userID, delta, reason, refID, trimText(note, 120), now()}
	}
	var got int
	if err := tx.QueryRow(q, args...).Scan(&got); err != nil {
		if err == sql.ErrNoRows {
			return 0, nil // 去重命中 / 封顶已满
		}
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return got, nil
}

// PointsOf 总分 = 流水合计（point_logs 是唯一权威）
func (s *Store) PointsOf(userID int64) int64 {
	var n int64
	_ = s.db.QueryRow(`SELECT COALESCE(SUM(delta),0) FROM point_logs WHERE user_id=?`, userID).Scan(&n)
	return n
}

func (s *Store) pointsToday(userID int64) int {
	var n int
	_ = s.db.QueryRow(`SELECT COALESCE(SUM(delta),0) FROM point_logs WHERE user_id=? AND substr(created_at,1,10)=?`,
		userID, gamifyDay()).Scan(&n)
	return n
}

func (s *Store) gamePointsToday(userID int64) int {
	var n int
	_ = s.db.QueryRow(`SELECT COALESCE(SUM(delta),0) FROM point_logs WHERE user_id=? AND reason='game' AND substr(created_at,1,10)=?`,
		userID, gamifyDay()).Scan(&n)
	return n
}

// pointStreak 连续获得积分的天数（今天还没动静则从昨天往回数）
func (s *Store) pointStreak(userID int64) int {
	rows, err := s.db.Query(`SELECT DISTINCT substr(created_at,1,10) d FROM point_logs WHERE user_id=? ORDER BY d DESC LIMIT 400`, userID)
	if err != nil {
		return 0
	}
	defer rows.Close()
	days := map[string]bool{}
	for rows.Next() {
		var d string
		if rows.Scan(&d) == nil {
			days[d] = true
		}
	}
	cursor := time.Now().UTC()
	if !days[cursor.Format("2006-01-02")] {
		cursor = cursor.AddDate(0, 0, -1)
	}
	n := 0
	for days[cursor.Format("2006-01-02")] {
		n++
		cursor = cursor.AddDate(0, 0, -1)
	}
	return n
}

// pointTitle 积分头衔（纯展示，给学员一个升级目标）
func pointTitle(points int64) string {
	switch {
	case points >= 2500:
		return "学习传奇"
	case points >= 1200:
		return "学习大学士"
	case points >= 600:
		return "学习举人"
	case points >= 300:
		return "学习秀才"
	case points >= 100:
		return "学习学徒"
	}
	return "学习新手"
}

// ---------------- 奖章 ----------------

type BadgeDef struct {
	Code string `json:"code"`
	Name string `json:"name"`
	Desc string `json:"desc"`
	Icon string `json:"icon"`
}

var badgeDefs = []BadgeDef{
	{"first_login", "初来乍到", "第一次登录平台", "spark"},
	{"first_practice", "小试牛刀", "第一次提交练习", "target"},
	{"perfect_1", "满分达人", "练习首次拿到满分", "star"},
	{"streak_3", "三日坚持", "连续 3 天获得积分", "fire"},
	{"streak_7", "七日之约", "连续 7 天获得积分", "fire"},
	{"streak_30", "月度学霸", "连续 30 天获得积分", "fire"},
	{"games_10", "游戏高手", "完成 10 局知识小游戏", "play"},
	{"points_100", "百分里程碑", "累计获得 100 积分", "chart"},
	{"points_500", "积分大亨", "累计获得 500 积分", "trophy"},
}

type badgeStats struct {
	points      int64
	submissions int
	perfects    int
	games       int
	streak      int
}

func (s *Store) badgeStatsFor(userID int64) badgeStats {
	var st badgeStats
	st.points = s.PointsOf(userID)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM practice_submissions WHERE student_id=?`, userID).Scan(&st.submissions)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM point_logs WHERE user_id=? AND reason='practice_perfect'`, userID).Scan(&st.perfects)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM game_sessions WHERE user_id=?`, userID).Scan(&st.games)
	st.streak = s.pointStreak(userID)
	return st
}

func badgeMet(code string, st badgeStats) bool {
	switch code {
	case "first_login":
		return st.points > 0
	case "first_practice":
		return st.submissions >= 1
	case "perfect_1":
		return st.perfects >= 1
	case "streak_3":
		return st.streak >= 3
	case "streak_7":
		return st.streak >= 7
	case "streak_30":
		return st.streak >= 30
	case "games_10":
		return st.games >= 10
	case "points_100":
		return st.points >= 100
	case "points_500":
		return st.points >= 500
	}
	return false
}

// checkBadges 评定并落库新达成的奖章，返回新获得的（供推送/响应展示）
func (s *Store) checkBadges(userID int64) []BadgeDef {
	earned := map[string]bool{}
	rows, err := s.db.Query(`SELECT code FROM user_badges WHERE user_id=?`, userID)
	if err == nil {
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				earned[c] = true
			}
		}
		rows.Close()
	}
	st := s.badgeStatsFor(userID)
	out := []BadgeDef{}
	for _, d := range badgeDefs {
		if earned[d.Code] || !badgeMet(d.Code, st) {
			continue
		}
		if _, err := s.db.Exec(`INSERT INTO user_badges(user_id, code, created_at) VALUES(?,?,?)`,
			userID, d.Code, now()); err != nil {
			continue // UNIQUE 兜底：并发下另一请求已插入
		}
		out = append(out, d)
	}
	return out
}

type EarnedBadge struct {
	BadgeDef
	EarnedAt string `json:"earned_at"`
}

func (s *Store) badgesOf(userID int64) []EarnedBadge {
	rows, err := s.db.Query(`SELECT code, created_at FROM user_badges WHERE user_id=? ORDER BY id`, userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	byCode := map[string]BadgeDef{}
	for _, d := range badgeDefs {
		byCode[d.Code] = d
	}
	out := []EarnedBadge{}
	for rows.Next() {
		var code, at string
		if rows.Scan(&code, &at) != nil {
			continue
		}
		if d, ok := byCode[code]; ok {
			out = append(out, EarnedBadge{BadgeDef: d, EarnedAt: at})
		}
	}
	return out
}

// ---------------- 排行榜 ----------------

type LeaderRow struct {
	UserID int64  `json:"user_id"`
	Name   string `json:"name"`
	Points int64  `json:"points"`
	Badges int    `json:"badges"`
}

// leaderboard 学员积分榜：all=累计总分，week=近 7 天流水合计（都聚合流水，与总分同源）
func (s *Store) leaderboard(scope string) ([]LeaderRow, error) {
	q := `SELECT l.user_id, u.display_name, SUM(l.delta),
		(SELECT COUNT(*) FROM user_badges b WHERE b.user_id = l.user_id)
		FROM point_logs l JOIN users u ON u.id = l.user_id
		WHERE u.role='student' AND u.status='active'`
	var args []any
	if scope == "week" {
		q += ` AND l.created_at >= ?`
		args = append(args, time.Now().UTC().AddDate(0, 0, -7).Format(time.RFC3339))
	}
	q += ` GROUP BY l.user_id HAVING SUM(l.delta) > 0 ORDER BY SUM(l.delta) DESC, l.user_id ASC LIMIT 1000`
	rows, err := s.db.Query(q, args...)
	return scanLeader(rows, err)
}

// quizSubjects 闯关可选科目：内置题库里选择/判断题 ≥3 道的科目
func quizSubjects() []string {
	counts := map[string]int{}
	for _, set := range questionBankSets {
		for _, q := range set.Questions {
			if q.Type == "choice" || q.Type == "judge" {
				counts[set.Subject]++
			}
		}
	}
	out := []string{}
	for _, subj := range []string{"english", "math", "chinese", "other"} {
		if counts[subj] >= 3 {
			out = append(out, subj)
		}
	}
	return out
}

func scanLeader(rows *sql.Rows, err error) ([]LeaderRow, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LeaderRow{}
	for rows.Next() {
		var r LeaderRow
		if err := rows.Scan(&r.UserID, &r.Name, &r.Points, &r.Badges); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------------- 小游戏会话（答案不出服务端） ----------------

type gameItem struct {
	q       PracticeQuestion // quiz 模式
	wordID  int64            // words 模式
	word    string
	meaning string
}

type gameSession struct {
	userID  int64
	mode    string
	items   []gameItem
	created time.Time
}

const (
	gameSessionTTL = 15 * time.Minute
	gameQuizCount  = 10
	gameWordCount  = 8
	gameWordTime   = 90 // 单词消消乐总时限（秒）
	gameQuizTime   = 15 // 闯关每题时限（秒）
)

var gameSessions = struct {
	sync.Mutex
	m map[string]*gameSession
}{m: map[string]*gameSession{}}

func newGameToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// putGameSession 登记会话：清过期会话 + 每用户只留最新一局（防囤会话撑内存，新开旧销）
func putGameSession(token string, gs *gameSession) {
	gameSessions.Lock()
	defer gameSessions.Unlock()
	nowT := time.Now()
	for k, v := range gameSessions.m {
		if nowT.Sub(v.created) > gameSessionTTL || v.userID == gs.userID {
			delete(gameSessions.m, k)
		}
	}
	gameSessions.m[token] = gs
}

// takeGameSession 取出并销毁会话（一次性，防重复交卷刷分）
func takeGameSession(token string, userID int64) *gameSession {
	gameSessions.Lock()
	defer gameSessions.Unlock()
	gs := gameSessions.m[token]
	if gs == nil || gs.userID != userID {
		return nil
	}
	delete(gameSessions.m, token)
	if time.Since(gs.created) > gameSessionTTL {
		return nil
	}
	return gs
}

// gameQuizQuestions 闯关选题：内置题库的选择/判断题，开箱即玩
func gameQuizQuestions(subject string, n int) []gameItem {
	pool := []BankQuestion{}
	for _, set := range questionBankSets {
		if subject != "" && set.Subject != subject {
			continue
		}
		for _, q := range set.Questions {
			if q.Type == "choice" || q.Type == "judge" {
				pool = append(pool, q)
			}
		}
	}
	mrand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	items := []gameItem{}
	for _, q := range pool {
		if len(items) >= n {
			break
		}
		items = append(items, gameItem{q: PracticeQuestion{
			Type: q.Type, Stem: q.Stem, Options: q.Options, Answer: q.Answer, Score: q.Score, Analysis: q.Analysis,
		}})
	}
	return items
}

// gameWords 消消乐选词：内置词表随机抽；跨表重复词去重，避免同文案两张牌误判配错
func gameWords(n int) []gameItem {
	pool := append(append([]wordPair{}, renai7aU12...), renai7aU34...)
	pool = append(pool, primaryWords...)
	pool = append(pool, cet4Words...)
	seen := map[string]bool{}
	uniq := []wordPair{}
	for _, p := range pool {
		if !seen[p.en] {
			seen[p.en] = true
			uniq = append(uniq, p)
		}
	}
	mrand.Shuffle(len(uniq), func(i, j int) { uniq[i], uniq[j] = uniq[j], uniq[i] })
	items := []gameItem{}
	for _, p := range uniq {
		if len(items) >= n {
			break
		}
		items = append(items, gameItem{wordID: -int64(len(items) + 1), word: p.en, meaning: p.zh})
	}
	return items
}

// recordGame 落一局游戏结果
func (s *Store) recordGame(userID int64, mode string, score, correct, total, durationSec int) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO game_sessions(user_id, mode, score, correct, total, duration_sec, created_at)
		VALUES(?,?,?,?,?,?,?)`, userID, mode, score, correct, total, durationSec, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) gamesPlayed(userID int64) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM game_sessions WHERE user_id=?`, userID).Scan(&n)
	return n
}

// gameScoreToPoints 得分换算积分：5 分 = 1 积分（闯关/消消乐满分都是 100 → 20 积分）
func gameScoreToPoints(score int) int {
	if score < 0 {
		return 0
	}
	return score / 5
}
