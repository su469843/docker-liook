package main

// 真实 whisper.cpp 端到端冒烟
//
// 默认跳过：CI 与开发机都不该依赖 30MB 模型和 ffmpeg。沙箱里这样跑：
//
//	SPEAK_E2E=1 \
//	WHISPER_CLI_PATH=/data/workspace/asr-bench/whisper.cpp/build/bin/whisper-cli \
//	WHISPER_MODEL_PATH=/data/workspace/asr-bench/models/ggml-tiny.en-q5_1.bin \
//	FFMPEG_PATH=/usr/bin/ffmpeg \
//	SPEAK_E2E_WAV=/data/tmp/chasr-impl/read.wav \
//	SPEAK_E2E_TEXT='The weather forecast predicts heavy rain tomorrow' \
//	SPEAK_E2E_WRONG_WAV=/data/tmp/chasr-impl/wrong.wav \
//	go test -count=1 -run TestSpeakingE2E -v .
//
// 两个 wav 由 espeak-ng 合成（scripts 里的冒烟脚本会生成到 /data/tmp/chasr-impl/），
// 也可换成真人录音：SPEAK_E2E_WAV 读的内容必须与 SPEAK_E2E_TEXT 一致，
// SPEAK_E2E_WRONG_WAV 是一段与题干无关的朗读，用来验证「读错了不会得高分」。

import (
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestSpeakingE2ERealASR(t *testing.T) {
	if os.Getenv("SPEAK_E2E") != "1" {
		t.Skip("需要 SPEAK_E2E=1，并配置 WHISPER_CLI_PATH / WHISPER_MODEL_PATH / FFMPEG_PATH")
	}
	wavPath := os.Getenv("SPEAK_E2E_WAV")
	if wavPath == "" {
		t.Fatal("SPEAK_E2E=1 但缺少 SPEAK_E2E_WAV")
	}
	wav, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("读取测试音频 %s: %v", wavPath, err)
	}
	if len(wav) < 1000 {
		t.Fatalf("测试音频只有 %d 字节，不像一段朗读", len(wav))
	}
	target := strings.TrimSpace(os.Getenv("SPEAK_E2E_TEXT"))
	if target == "" {
		target = speakTarget
	}

	// disableASR=false：沿用进程环境里的真实引擎配置
	e := buildSpeakEnv(t, false, target)
	conf := e.api.speakSettings()
	if !conf.Enabled {
		t.Fatalf("SPEAK_E2E=1 但引擎未就绪: %s", conf.Reason)
	}
	t.Logf("引擎 %s / 模型 %s / threads=%d / 上限 %ds", conf.CLI, conf.ModelName, conf.Threads, conf.MaxSec)

	// 学员端 status 应报「已就绪」
	var st map[string]any
	decodeAs(t, speakGet(t, e.student, "/api/speaking/status"), 200, &st)
	if st["enabled"] != true {
		t.Fatalf("配置齐全时 status 应 enabled=true: %v", st)
	}

	att := e.uploadBytes(t, "read.wav", wav)
	var sc SpeakingScore
	decodeAs(t, e.score(t, e.student, e.qid, att.Key), 200, &sc)
	t.Logf("识别=%q 总分=%.1f 准确=%.1f 完整=%.1f 清晰=%.1f 流畅=%.1f wpm=%.1f 时长=%.2fs",
		sc.Transcript, sc.Overall, sc.Accuracy, sc.Completeness, sc.Clarity, sc.Fluency, sc.WPM, sc.Duration)

	if !sc.Recognized {
		t.Fatalf("正确朗读被判为未识别：transcript=%q message=%q", sc.Transcript, sc.Message)
	}
	if sc.Overall <= 0 || sc.Overall > 100 {
		t.Fatalf("总分异常: %.1f", sc.Overall)
	}
	for name, v := range map[string]float64{"accuracy": sc.Accuracy, "completeness": sc.Completeness,
		"clarity": sc.Clarity, "fluency": sc.Fluency} {
		if v < 0 || v > 100 {
			t.Fatalf("%s 越界: %.1f", name, v)
		}
	}
	if strings.TrimSpace(sc.Transcript) == "" {
		t.Fatal("识别文本为空")
	}
	if sc.Duration <= 0.3 {
		t.Fatalf("录音时长异常: %.2f", sc.Duration)
	}
	if sc.Model == "" || sc.Message == "" {
		t.Fatalf("结果缺少模型名或提示文案: %+v", sc)
	}
	ref := normalizeSpeakingText(target)
	if len(sc.Words) != len(ref) {
		t.Fatalf("逐词反馈应为 %d 项，实际 %d 项: %+v", len(ref), len(sc.Words), sc.Words)
	}
	matched := 0
	for i, w := range sc.Words {
		if w.Target != ref[i].Word {
			t.Fatalf("第 %d 个反馈词与题干不符: %+v", i, w)
		}
		switch w.Status {
		case "match", "sub", "miss":
		default:
			t.Fatalf("非法状态 %q: %+v", w.Status, w)
		}
		if w.Status == "match" {
			matched++
		}
		if w.Status == "miss" && w.Heard != "" {
			t.Fatalf("缺词不应带识别内容: %+v", w)
		}
		if w.Confidence < 0 || w.Confidence > 1 {
			t.Fatalf("置信度越界: %+v", w)
		}
	}
	if matched*2 < len(ref) {
		t.Fatalf("正确朗读至少应匹配一半词，实际 %d/%d: %+v", matched, len(ref), sc.Words)
	}
	if sc.Accuracy < 60 {
		t.Fatalf("正确朗读的准确率过低: %.1f（transcript=%q）", sc.Accuracy, sc.Transcript)
	}

	// 交卷：已评分的录音直接计入总分，不再重复跑引擎
	code, sub := e.submit(t, map[int64]string{e.qid: att.Key})
	if code != 201 {
		t.Fatalf("交卷失败 %d", code)
	}
	if !sub.Graded || sub.Status != "graded" {
		t.Fatalf("真实评分后交卷应直接出分: %+v", sub)
	}
	if want := 10 * sc.Overall / 100; math.Abs(sub.Score-want) > 0.11 {
		t.Fatalf("总分与即时评分不一致：期望 %.2f 实际 %.2f", want, sub.Score)
	}
	qa := answerOf(&sub, e.qid)
	if qa.Speaking == nil || qa.Speaking.Transcript != sc.Transcript {
		t.Fatalf("交卷结果里的识别文本应与即时评分一致: %+v", qa)
	}
	if qa.Correct != (sc.Overall >= speakPassScore) {
		t.Fatalf("答对标记应与及格线一致: %+v overall=%.1f", qa, sc.Overall)
	}

	// 读错内容：不能得高分
	wrongPath := os.Getenv("SPEAK_E2E_WRONG_WAV")
	if wrongPath == "" {
		t.Log("未提供 SPEAK_E2E_WRONG_WAV，跳过误读校验")
		return
	}
	wrong, err := os.ReadFile(wrongPath)
	if err != nil {
		t.Fatalf("读取 %s: %v", wrongPath, err)
	}
	// 上一份练习已经交卷，另开一份现场（buildSpeakEnv 会接管 testBase）
	e2 := buildSpeakEnv(t, false, target)
	att2 := e2.uploadBytes(t, "wrong.wav", wrong)
	resp := e2.score(t, e2.student, e2.qid, att2.Key)
	if resp.StatusCode != 200 {
		t.Logf("误读音频被接口拒绝（同样可接受）：%s", readSpeakBody(t, resp))
		return
	}
	var ws SpeakingScore
	decodeAs(t, resp, 200, &ws)
	t.Logf("误读结果：识别=%q 总分=%.1f 准确=%.1f recognized=%v", ws.Transcript, ws.Overall, ws.Accuracy, ws.Recognized)
	if ws.Overall >= 60 {
		t.Fatalf("读错内容却拿到高分 %.1f（transcript=%q）", ws.Overall, ws.Transcript)
	}
	if ws.Recognized && ws.Accuracy >= 50 {
		t.Fatalf("读错内容的准确率过高: %.1f", ws.Accuracy)
	}
}

func readSpeakBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return string(b)
}
