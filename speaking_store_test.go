package main

// speaking_scores 表：建表、保存、冲突覆盖、读取与级联删除

import (
	"database/sql"
	"errors"
	"testing"
)

func openSpeakStore(t *testing.T) *Store {
	t.Helper()
	db, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("打开数据库: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func sampleSpeaking(practiceID, studentID, questionID int64, fileKey string) *SpeakingScore {
	return &SpeakingScore{
		PracticeID: practiceID, StudentID: studentID, QuestionID: questionID, FileKey: fileKey,
		Target: "the weather forecast predicts heavy rain", Transcript: "the weather forcast predicts heavy rain",
		Overall: 78.5, Accuracy: 83.3, Completeness: 100, Clarity: 61.2, Fluency: 70,
		WPM: 118.4, Duration: 6.1, Recognized: true, Graded: true,
		Message: "良好，个别词再读清楚一点会更好", Model: "tiny.en",
		Words: []SpeakingWord{
			{Target: "the", Status: "match"},
			{Target: "weather", Status: "match", Confidence: 0.96},
			{Target: "forecast", Heard: "forcast", Status: "sub", Confidence: 0.42},
			{Target: "predicts", Status: "match", Confidence: 0.88},
		},
		Extras: []string{"um"},
	}
}

func TestSpeakingSaveAndGet(t *testing.T) {
	db := openSpeakStore(t)
	sc := sampleSpeaking(1, 2, 3, "practice/1/2/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.webm")
	if err := db.SaveSpeakingScore(sc); err != nil {
		t.Fatalf("保存评分: %v", err)
	}
	if sc.ID == 0 {
		t.Fatal("保存后应回填 ID")
	}
	got, err := db.GetSpeakingScore(1, 2, 3, sc.FileKey)
	if err != nil {
		t.Fatalf("读取评分: %v", err)
	}
	if got.Overall != 78.5 || got.Accuracy != 83.3 || !got.Recognized {
		t.Fatalf("数值列回读异常: %+v", got)
	}
	if got.Message != sc.Message || len(got.Words) != 4 || got.Words[2].Heard != "forcast" {
		t.Fatalf("detail 列回读异常: %+v", got)
	}
	if got.WPM != 118.4 {
		t.Fatalf("wpm 回读异常: %.1f", got.WPM)
	}
	if got.Model != "tiny.en" || got.Duration != 6.1 || got.CreatedAt == "" {
		t.Fatalf("模型/时长/时间回读异常: %+v", got)
	}
	if _, err := db.GetSpeakingScore(1, 2, 99, sc.FileKey); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("不存在的题目应 ErrNoRows，实际 %v", err)
	}
	if _, err := db.GetSpeakingScore(1, 2, 3, "practice/1/2/deadbeef.webm"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("不存在的文件应 ErrNoRows，实际 %v", err)
	}
	if _, err := db.GetSpeakingScore(1, 2, 3, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("空 key 应 ErrNoRows，实际 %v", err)
	}
}

func TestSpeakingUpsertAndLatest(t *testing.T) {
	db := openSpeakStore(t)
	key := "practice/5/6/7/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.wav"
	sc := sampleSpeaking(5, 6, 7, key)
	if err := db.SaveSpeakingScore(sc); err != nil {
		t.Fatal(err)
	}
	// 同一段录音重评：覆盖而不是新增
	sc2 := sampleSpeaking(5, 6, 7, key)
	sc2.Overall = 91
	sc2.Message = "太棒了"
	sc2.Words = nil
	if err := db.SaveSpeakingScore(sc2); err != nil {
		t.Fatal(err)
	}
	again, err := db.GetSpeakingScore(5, 6, 7, key)
	if err != nil {
		t.Fatal(err)
	}
	if again.Overall != 91 || again.Message != "太棒了" {
		t.Fatalf("同文件重评应覆盖: %+v", again)
	}
	if len(again.Words) != 0 {
		t.Fatalf("覆盖后不应残留旧逐词反馈: %+v", again.Words)
	}
	// 换一段录音：新增一条，最新的是它
	key2 := "practice/5/6/7/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.wav"
	sc3 := sampleSpeaking(5, 6, 7, key2)
	sc3.Overall = 42
	if err := db.SaveSpeakingScore(sc3); err != nil {
		t.Fatal(err)
	}
	latest, err := db.GetLatestSpeakingScore(5, 6, 7)
	if err != nil {
		t.Fatal(err)
	}
	if latest.FileKey != key2 || latest.Overall != 42 {
		t.Fatalf("应取最近一条: %+v", latest)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM speaking_scores`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("同一练习同一题两段录音应有 2 行，实际 %d", n)
	}
	if err := db.SaveSpeakingScore(nil); err == nil {
		t.Fatal("空记录应报错")
	}
	if err := db.SaveSpeakingScore(&SpeakingScore{FileKey: "x"}); err == nil {
		t.Fatal("缺少归属信息应报错")
	}
}

func TestSpeakingDeleteWithPractice(t *testing.T) {
	db := openSpeakStore(t)
	pid, err := db.CreatePractice(&Practice{CourseID: 1, TeacherID: 1, Title: "口语", Kind: "speaking", Subject: "english", Published: true},
		[]PracticeQuestion{{Type: "speak", Stem: "hello world", Score: 10}})
	if err != nil {
		t.Fatalf("创建练习: %v", err)
	}
	qs, err := db.GetQuestions(pid)
	if err != nil || len(qs) != 1 {
		t.Fatalf("题目回读: %v %d", err, len(qs))
	}
	key := newPracticeFileKey(pid, 9, ".wav")
	if err := db.SaveSpeakingScore(sampleSpeaking(pid, 9, qs[0].ID, key)); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteSpeakingScores(pid); err != nil {
		t.Fatalf("删除评分: %v", err)
	}
	if _, err := db.GetSpeakingScore(pid, 9, qs[0].ID, key); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("删除后不应再查到: %v", err)
	}
	// DeletePractice 事务里应顺带清掉评分
	if err := db.SaveSpeakingScore(sampleSpeaking(pid, 9, qs[0].ID, key)); err != nil {
		t.Fatal(err)
	}
	if err := db.DeletePractice(pid); err != nil {
		t.Fatalf("删除练习: %v", err)
	}
	var n int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM speaking_scores WHERE practice_id = ?`, pid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("删除练习后仍残留 %d 条口语评分", n)
	}
}
