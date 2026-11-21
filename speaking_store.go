package main

// 英语口语跟读：评分结果模型与 SQLite 存取
//
// 设计要点：
//   - speaking_scores 是「审计 + 重查」表：一段录音（file_key）对应一条评分，
//     重复评分同一文件用 ON CONFLICT 覆盖，换一段录音则新增一条；
//   - 交卷时把最新一条按 file_key 取出来塞进 practice_submissions.answers 的
//     speaking 字段，学员/老师看成绩不需要再 JOIN 这张表；
//   - 逐词反馈、提示文案等体积可变的内容放在 detail（JSON）列，
//     数字项保留独立列，方便以后做统计。

import (
	"database/sql"
	"encoding/json"
	"strings"
)

// SpeakingScore 一次口语跟读评分的结果
type SpeakingScore struct {
	ID           int64          `json:"id,omitempty"`
	PracticeID   int64          `json:"practice_id,omitempty"`
	StudentID    int64          `json:"student_id,omitempty"`
	QuestionID   int64          `json:"question_id,omitempty"`
	FileKey      string         `json:"file_key,omitempty"`
	Target       string         `json:"target,omitempty"`
	Transcript   string         `json:"transcript,omitempty"`
	Overall      float64        `json:"overall"`
	Accuracy     float64        `json:"accuracy"`
	Completeness float64        `json:"completeness"`
	Clarity      float64        `json:"clarity"`
	Fluency      float64        `json:"fluency"`
	WPM          float64        `json:"wpm,omitempty"`
	Duration     float64        `json:"duration,omitempty"`
	Recognized   bool           `json:"recognized"`
	Graded       bool           `json:"graded"`
	Message      string         `json:"message,omitempty"`
	Words        []SpeakingWord `json:"words,omitempty"`
	Extras       []string       `json:"extras,omitempty"`
	Model        string         `json:"model,omitempty"`
	CreatedAt    string         `json:"created_at,omitempty"`
}

// speakDetail 可变长内容存 detail 列
type speakDetail struct {
	Message string         `json:"message,omitempty"`
	Words   []SpeakingWord `json:"words,omitempty"`
	Extras  []string       `json:"extras,omitempty"`
	WPM     float64        `json:"wpm,omitempty"`
}

func (s *Store) ensureSpeakingSchema() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS speaking_scores(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  practice_id INTEGER NOT NULL,
  student_id INTEGER NOT NULL,
  question_id INTEGER NOT NULL,
  file_key TEXT NOT NULL,
  target TEXT NOT NULL DEFAULT '',
  transcript TEXT NOT NULL DEFAULT '',
  overall REAL NOT NULL DEFAULT 0,
  accuracy REAL NOT NULL DEFAULT 0,
  completeness REAL NOT NULL DEFAULT 0,
  clarity REAL NOT NULL DEFAULT 0,
  fluency REAL NOT NULL DEFAULT 0,
  recognized INTEGER NOT NULL DEFAULT 0,
  detail TEXT NOT NULL DEFAULT '{}',
  model TEXT NOT NULL DEFAULT '',
  duration REAL NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_speaking_unique ON speaking_scores(practice_id, student_id, question_id, file_key);
CREATE INDEX IF NOT EXISTS idx_speaking_question ON speaking_scores(practice_id, student_id, question_id);
`)
	return err
}

func (s *Store) SaveSpeakingScore(sc *SpeakingScore) error {
	if sc == nil || sc.PracticeID == 0 || sc.StudentID == 0 || sc.QuestionID == 0 || sc.FileKey == "" {
		return sql.ErrNoRows
	}
	detail, _ := json.Marshal(speakDetail{Message: sc.Message, Words: sc.Words, Extras: sc.Extras, WPM: sc.WPM})
	_, err := s.db.Exec(`INSERT INTO speaking_scores(
		practice_id, student_id, question_id, file_key, target, transcript, overall, accuracy,
		completeness, clarity, fluency, recognized, detail, model, duration, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(practice_id, student_id, question_id, file_key) DO UPDATE SET
			target = excluded.target, transcript = excluded.transcript, overall = excluded.overall,
			accuracy = excluded.accuracy, completeness = excluded.completeness, clarity = excluded.clarity,
			fluency = excluded.fluency, recognized = excluded.recognized, detail = excluded.detail,
			model = excluded.model, duration = excluded.duration, created_at = excluded.created_at`,
		sc.PracticeID, sc.StudentID, sc.QuestionID, sc.FileKey, sc.Target, sc.Transcript, sc.Overall,
		sc.Accuracy, sc.Completeness, sc.Clarity, sc.Fluency, boolInt(sc.Recognized), string(detail),
		sc.Model, sc.Duration, now())
	if err != nil {
		return err
	}
	// 冲突走 UPDATE 时 last_insert_rowid 不可靠：回查真实行 id 再回填
	_ = s.db.QueryRow(`SELECT id FROM speaking_scores WHERE practice_id=? AND student_id=? AND question_id=? AND file_key=?`,
		sc.PracticeID, sc.StudentID, sc.QuestionID, sc.FileKey).Scan(&sc.ID)
	return nil
}

// scanSpeaking 一行的公共列 + detail 列
func scanSpeaking(sc scanner) (*SpeakingScore, error) {
	var out SpeakingScore
	var recognized int
	var detail string
	err := sc.Scan(&out.ID, &out.PracticeID, &out.StudentID, &out.QuestionID, &out.FileKey, &out.Target,
		&out.Transcript, &out.Overall, &out.Accuracy, &out.Completeness, &out.Clarity, &out.Fluency,
		&recognized, &detail, &out.Model, &out.Duration, &out.CreatedAt)
	if err != nil {
		return nil, err
	}
	out.Recognized = recognized == 1
	if detail != "" && detail != "{}" {
		var d speakDetail
		if err := json.Unmarshal([]byte(detail), &d); err == nil {
			out.Message = d.Message
			out.Words = d.Words
			out.Extras = d.Extras
			if out.WPM == 0 {
				out.WPM = d.WPM
			}
		}
	}
	return &out, nil
}

const speakingSelect = `SELECT id, practice_id, student_id, question_id, file_key, target, transcript,
	overall, accuracy, completeness, clarity, fluency, recognized, detail, model, duration, created_at
	FROM speaking_scores`

// GetSpeakingScore 取某段录音的评分结果（同一文件只有一条，重复评分是覆盖）
func (s *Store) GetSpeakingScore(practiceID, studentID, questionID int64, fileKey string) (*SpeakingScore, error) {
	if fileKey == "" {
		return nil, sql.ErrNoRows
	}
	return scanSpeaking(s.db.QueryRow(speakingSelect+` WHERE practice_id = ? AND student_id = ?
		AND question_id = ? AND file_key = ?`, practiceID, studentID, questionID, fileKey))
}

// GetLatestSpeakingScore 取某道题最近一次的评分（老师查看 / 兜底重查用）
func (s *Store) GetLatestSpeakingScore(practiceID, studentID, questionID int64) (*SpeakingScore, error) {
	return scanSpeaking(s.db.QueryRow(speakingSelect+` WHERE practice_id = ? AND student_id = ?
		AND question_id = ? ORDER BY id DESC LIMIT 1`, practiceID, studentID, questionID))
}

func (s *Store) DeleteSpeakingScores(practiceID int64) error {
	_, err := s.db.Exec(`DELETE FROM speaking_scores WHERE practice_id = ?`, practiceID)
	return err
}

// clampSpeakingMessage 结果文案长度保护（题干最长 500 字符，文案本身很短）
func clampSpeakingMessage(s string) string {
	return trimText(s, 300)
}

// normalizeSpeakingWords 反馈词表长度夹紧，防止异常识别结果把 answers JSON 撑爆
func normalizeSpeakingWords(sc *SpeakingScore) {
	if sc == nil {
		return
	}
	sc.Message = clampSpeakingMessage(sc.Message)
	sc.Target = trimText(sc.Target, 500)
	sc.Transcript = trimText(sc.Transcript, 2000)
	if len(sc.Words) > speakMaxWordFeedback {
		sc.Words = sc.Words[:speakMaxWordFeedback]
	}
	for i := range sc.Words {
		sc.Words[i].Target = strings.TrimSpace(sc.Words[i].Target)
		sc.Words[i].Heard = strings.TrimSpace(sc.Words[i].Heard)
	}
	if len(sc.Extras) > speakMaxExtraWords {
		sc.Extras = sc.Extras[:speakMaxExtraWords]
	}
}
