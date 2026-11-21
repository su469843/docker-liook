package main

// 口语跟读评分算法单测：归一化、词级对齐、四项分数、幻觉拦截、whisper JSON 解析

import (
	"math"
	"strings"
	"testing"
)

func TestNormalizeSpeakingText(t *testing.T) {
	words := func(s string) []string {
		ws := normalizeSpeakingText(s)
		out := make([]string, len(ws))
		for i, w := range ws {
			out[i] = w.Word
		}
		return out
	}
	cases := []struct {
		in   string
		want string
	}{
		{"The, weather FORECAST!", "the weather forecast"},
		{"Don't panic — it's 3 o'clock.", "do not panic it is three of the clock"},
		{"I can't believe it's 20 years.", "i cannot believe it is twenty years"},
		{"well-known facts w/r/t apples", "well known facts w r t apples"},
		{"“It’s a nice day.”", "it is a nice day"},
		{"  many    spaces\tand\nnewlines ", "many spaces and newlines"},
		{"no digits 99 here", "no digits 99 here"},
		{"1 5 12 20 21", "one five twelve twenty 21"},
	}
	for _, c := range cases {
		got := strings.Join(words(c.in), " ")
		if got != c.want {
			t.Errorf("归一化 %q = %q，期望 %q", c.in, got, c.want)
		}
	}
	// 目标侧与识别侧走同一套归一化：缩写 / 数字差异不能算读错
	if strings.Join(words("Don't stop"), " ") != strings.Join(words("do not  stop."), " ") {
		t.Fatal("缩写展开后两侧应一致")
	}
}

func TestAlignSpeakingWords(t *testing.T) {
	count := func(ref, hyp string) (m, s, d, i int) {
		ops := alignSpeakingWords(normalizeSpeakingText(ref), speakHypFromText(hyp))
		for _, op := range ops {
			switch op.Kind {
			case 'M':
				m++
			case 'S':
				s++
			case 'D':
				d++
			case 'I':
				i++
			}
		}
		return
	}
	if m, s, d, i := count("the weather forecast is nice", "the weather forecast is nice"); m != 5 || s+d+i != 0 {
		t.Fatalf("完全一致应全部匹配，实际 M=%d S=%d D=%d I=%d", m, s, d, i)
	}
	if m, s, d, i := count("the weather forecast is nice", "the weather forcast is"); m != 4 || s != 0 || d != 1 || i != 0 {
		// forcast 与 forecast 不同 → 替换；nice 缺失 → 缺词
		if m != 3 || s != 1 || d != 1 || i != 0 {
			t.Fatalf("替换+缺词统计异常 M=%d S=%d D=%d I=%d", m, s, d, i)
		}
	}
	if m, s, d, i := count("a b", "a x y b"); m != 2 || s != 0 || d != 0 || i != 2 {
		t.Fatalf("多词统计异常 M=%d S=%d D=%d I=%d", m, s, d, i)
	}
	if ops := alignSpeakingWords(nil, nil); len(ops) != 0 {
		t.Fatal("空序列不应产生操作")
	}
}

func TestScoreSpeakingTextPerfect(t *testing.T) {
	target := "The weather forecast predicts heavy rain tomorrow"
	sc := scoreSpeakingText(target, target, speakHypFromText(target), 0)
	if !sc.Recognized {
		t.Fatalf("完全读对被判为未识别: %+v", sc)
	}
	if sc.Accuracy != 100 || sc.Completeness != 100 {
		t.Fatalf("准确/完整度应 100，实际 %.1f/%.1f", sc.Accuracy, sc.Completeness)
	}
	if sc.Clarity != 100 {
		t.Fatalf("置信度全 1 时 clarity 应 100，实际 %.1f", sc.Clarity)
	}
	if sc.Fluency != 70 {
		t.Fatalf("无时长时流利度应中性 70，实际 %.1f", sc.Fluency)
	}
	// 45 + 15 + 20 + 14
	if sc.Overall != 94 {
		t.Fatalf("总分应为 94，实际 %.1f", sc.Overall)
	}
	if sc.Message == "" {
		t.Fatal("缺少提示文案")
	}
	if len(sc.Words) != 7 {
		t.Fatalf("逐词反馈数量异常: %d", len(sc.Words))
	}
	for _, w := range sc.Words {
		if w.Status != "match" {
			t.Fatalf("逐词反馈应全部 match: %+v", sc.Words)
		}
	}
}

func TestScoreSpeakingTextPartial(t *testing.T) {
	target := "the weather forecast predicts heavy rain"
	hyp := "the weather" // 只读了前两个词
	sc := scoreSpeakingText(target, hyp, speakHypFromText(hyp), 0)
	if sc.Accuracy < 30 || sc.Accuracy > 40 {
		t.Fatalf("准确率应约 33.3，实际 %.1f", sc.Accuracy)
	}
	if sc.Completeness < 30 || sc.Completeness > 40 {
		t.Fatalf("完整度应约 33.3，实际 %.1f", sc.Completeness)
	}
	if sc.Overall > 50 {
		t.Fatalf("准确率低于 50 时总分必须封顶 50，实际 %.1f", sc.Overall)
	}
	if !sc.Recognized {
		t.Fatal("读得少但仍识别到了内容，不应判为未识别")
	}
	miss := 0
	for _, w := range sc.Words {
		if w.Status == "miss" {
			miss++
		}
	}
	if miss != 4 {
		t.Fatalf("应有 4 个缺词，实际 %d（%+v）", miss, sc.Words)
	}
}

func TestScoreSpeakingTextMismatch(t *testing.T) {
	target := "the weather forecast predicts heavy rain across the region tomorrow"
	hyp := "i love programming in python and java and c and go"
	sc := scoreSpeakingText(target, hyp, speakHypFromText(hyp), 5)
	if sc.Recognized {
		t.Fatalf("文本完全不匹配应判未识别: %+v", sc)
	}
	if sc.Overall != 0 {
		t.Fatalf("未识别时总分应为 0，实际 %.1f", sc.Overall)
	}
	// 未识别时四项分数一并归零：对齐结果不可信，不能留下「完整度 100 / 总分 0」
	if sc.Accuracy != 0 || sc.Completeness != 0 || sc.Clarity != 0 || sc.Fluency != 0 || sc.WPM != 0 {
		t.Fatalf("未识别时子项分数应全部归零: %+v", sc)
	}
	if sc.Transcript == "" {
		t.Fatal("未识别也要保留识别原文，老师批改时看得到学员实际读了什么")
	}
	if !strings.Contains(sc.Message, "重录") {
		t.Fatalf("未识别应提示重录，实际 %q", sc.Message)
	}
}

func TestScoreSpeakingTextSilence(t *testing.T) {
	sc := scoreSpeakingText("the weather forecast", "", nil, 1)
	if sc.Recognized || sc.Overall != 0 {
		t.Fatalf("静音应判未识别且 0 分: %+v", sc)
	}
	if !strings.Contains(sc.Message, "重录") {
		t.Fatalf("静音要给可行动的提示，实际 %q", sc.Message)
	}
	// 未识别时不给逐词反馈：对齐结果本身不可信（可能是 whisper 幻觉循环），
	// 前端只显示「没听清，请重录」，不宣称「每个词都漏读」。
	if len(sc.Words) != 0 {
		t.Fatalf("未识别时不应编造逐词反馈: %+v", sc.Words)
	}
}

func TestScoreSpeakingEmptyTarget(t *testing.T) {
	sc := scoreSpeakingText("", "hello", speakHypFromText("hello"), 1)
	if sc.Recognized || sc.Overall != 0 {
		t.Fatalf("空题干不应给分: %+v", sc)
	}
}

func TestSpeakHasRepetitionLoop(t *testing.T) {
	yes := strings.Fields("hello world foo hello world foo hello world foo")
	if !speakHasRepetitionLoop(yes) {
		t.Fatal("应识别出幻觉循环")
	}
	if speakHasRepetitionLoop(strings.Fields("hello world foo hello world foo")) {
		t.Fatal("只重复两次不应判循环")
	}
	// 目标文本本身就重复时，不能把学员判成幻觉
	target := "i have a dream i have a dream i have a dream"
	sc := scoreSpeakingText(target, target, speakHypFromText(target), 0)
	if !sc.Recognized {
		t.Fatalf("重复句式读对应判识别成功: %+v", sc)
	}
}

func TestSpeakClarityUsesConfidence(t *testing.T) {
	target := "the weather forecast predicts heavy rain"
	hyp := normalizeSpeakingText(target)
	for i := range hyp {
		hyp[i].P = 0.55 // 全部低置信
	}
	low := scoreSpeakingText(target, target, hyp, 0)
	for i := range hyp {
		hyp[i].P = 0.95
	}
	high := scoreSpeakingText(target, target, hyp, 0)
	if !(high.Clarity > low.Clarity) {
		t.Fatalf("高置信 clarity 应更高：high=%.1f low=%.1f", high.Clarity, low.Clarity)
	}
	if low.Overall > high.Overall {
		t.Fatalf("总分应随清晰度单调：low=%.1f high=%.1f", low.Overall, high.Overall)
	}
	if high.Overall > 100 || low.Overall < 0 {
		t.Fatal("总分越界")
	}
}

func TestSpeakClarityNoUsableWordsIsNeutral(t *testing.T) {
	if got := speakClarity(nil); got != 70 {
		t.Fatalf("没有可用实义词时应给中性 70，实际 %.1f", got)
	}
	if got := speakClarity([]float64{1, 1, 1}); got != 100 {
		t.Fatalf("置信度全 1 应 100，实际 %.1f", got)
	}
	if got := speakClarity([]float64{0.5}); got != 0 {
		t.Fatalf("均值 0.5 应是 0 分起点，实际 %.1f", got)
	}
	if got := speakClarity([]float64{0.5, 0.29}); got < 0 || got > 25 {
		t.Fatalf("低置信惩罚异常: %.1f", got)
	}
}

func TestSpeakFluencyPaceAndPauses(t *testing.T) {
	// 12 词 / 12 秒 = 60 WPM → 慢速惩罚
	plain := normalizeSpeakingText("one two three four five six seven eight nine ten eleven twelve")
	for i := range plain {
		plain[i].P = 1
	}
	if sc, _ := speakFluency(plain, 12); sc >= 100 || sc <= 60 {
		t.Fatalf("慢速应扣分，实际 %.1f", sc)
	}
	// 正常语速：12 词 / 6 秒 = 120 WPM，无停顿
	fast := make([]SpeakWord, len(plain))
	copy(fast, plain)
	for i := range fast {
		fast[i].From = int64(i * 500)
		fast[i].To = int64(i*500 + 400)
	}
	if sc, wpm := speakFluency(fast, 6); sc != 100 || wpm != 120 {
		t.Fatalf("正常语速无停顿应满分，实际 %.1f / %.1f wpm", sc, wpm)
	}
	// 同样语速但每词间 300ms 空隙 → 扣分
	slowGap := make([]SpeakWord, len(fast))
	copy(slowGap, fast)
	for i := range slowGap {
		slowGap[i].From = int64(i * 800)
		slowGap[i].To = int64(i*800 + 400)
	}
	if sc, _ := speakFluency(slowGap, 9.6); sc >= 100 {
		t.Fatalf("长停顿应扣分，实际 %.1f", sc)
	}
	// ≥800ms 的停顿额外惩罚
	pause := make([]SpeakWord, len(fast))
	copy(pause, fast)
	for i := range pause {
		pause[i].From = int64(i * 1200)
		pause[i].To = int64(i*1200 + 300)
	}
	scPause, _ := speakFluency(pause, 14)
	if scPause > 55 {
		t.Fatalf("多次长停顿应明显扣分，实际 %.1f", scPause)
	}
	if sc, _ := speakFluency(nil, 0); !math.IsNaN(sc) && sc != 70 {
		t.Fatalf("无时长应中性 70，实际 %.1f", sc)
	}
}

func TestParseWhisperJSON(t *testing.T) {
	// 结构取自沙箱实测的 whisper-cli -ojf 输出
	data := []byte(`{
	"transcription": [
		{
			"offsets": {"from": 0, "to": 2000},
			"text": " The wea ther forecast is 20 nice",
			"tokens": [
				{"text": "[_BEG_]", "offsets": {"from": 0, "to": 0}, "id": 50363, "p": 0.605556},
				{"text": " The", "offsets": {"from": 30, "to": 220}, "id": 383, "p": 0.129483},
				{"text": " wea", "offsets": {"from": 220, "to": 500}, "id": 1, "p": 0.9},
				{"text": "ther", "offsets": {"from": 500, "to": 740}, "id": 2, "p": 0.42},
				{"text": " forecast", "offsets": {"from": 740, "to": 1330}, "id": 3, "p": 0.97},
				{"text": "\n", "offsets": {"from": 1330, "to": 1330}, "id": 4, "p": 0.99},
				{"text": " is", "offsets": {"from": 1330, "to": 1400}, "id": 5, "p": 0.5},
				{"text": " [00:00:01.400 --> 00:00:01.500]", "offsets": {"from": 1400, "to": 1500}, "id": 6, "p": 0.9},
				{"text": " 20", "offsets": {"from": 1500, "to": 1700}, "id": 7, "p": 0.8},
				{"text": " nice", "offsets": {"from": 1700, "to": 1900}, "id": 8, "p": 0.3}
			]
		},
		{
			"tokens": [
				{"text": " don't stop", "offsets": {"from": 1900, "to": 2200}, "id": 9, "p": 0.7}
			]
		}
	]
}`)
	transcript, hyp, err := parseWhisperJSON(data)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if !strings.Contains(transcript, "The") {
		t.Fatalf("原文应保留 segment 文本: %q", transcript)
	}
	got := make([]string, 0, len(hyp))
	for _, h := range hyp {
		got = append(got, h.Word)
	}
	want := []string{"the", "weather", "forecast", "is", "twenty", "nice", "do", "not", "stop"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("词序列 = %v，期望 %v", got, want)
	}
	// BPE 合并：wea+ther 的置信度取最小值，时间戳覆盖整词
	if hyp[1].Word != "weather" || hyp[1].P != 0.42 || hyp[1].From != 220 || hyp[1].To != 740 {
		t.Fatalf("BPE 合并异常: %+v", hyp[1])
	}
	// 特殊 token 被跳过：The 之后就是 wea
	if hyp[0].Word != "the" || hyp[0].From != 30 {
		t.Fatalf("首词异常: %+v", hyp[0])
	}
	// 缩写展开后共享同一时间戳
	if hyp[6].Word != "do" || hyp[7].Word != "not" || hyp[7].From != 1900 {
		t.Fatalf("缩写展开异常: %+v %+v %+v", hyp[6], hyp[7], hyp[8])
	}
	if _, _, err := parseWhisperJSON([]byte("not json")); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	tr, ws, err := parseWhisperJSON([]byte(`{"transcription":[]}`))
	if err != nil || tr != "" || len(ws) != 0 {
		t.Fatalf("空输出应返回空结果: %q %v %v", tr, ws, err)
	}
}

func TestParseWhisperJSONMissingProbability(t *testing.T) {
	// 字段缺失（p=0）时不能把 clarity 压成 0
	_, hyp, err := parseWhisperJSON([]byte(`{"transcription":[{"tokens":[{"text":" hello","offsets":{"from":0,"to":500}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(hyp) != 1 || hyp[0].P != 1 {
		t.Fatalf("缺失概率应按中性 1 处理: %+v", hyp)
	}
}

func TestParseWhisperJSONSpecialTokens(t *testing.T) {
	// 沙箱实测：新版 whisper.cpp 的 -ojf 句尾给的是尖括号结束标记，且不带前导空格，
	// 旧版给的是 [_BEG_] / [00:00:00.000 --> ...] 方括号形式。两种都必须过滤干净，
	// 否则结束标记会被 BPE 拼接逻辑粘到最后一个词上，把明明读对的词判成读错。
	data := []byte(`{"transcription":[{"text":" The weather forecast predicts heavy rain tomorrow ","tokens":[
		{"text":"[_BEG_]","offsets":{"from":0,"to":0},"p":0.0891},
		{"text":" The","offsets":{"from":10,"to":240},"p":0.4422},
		{"text":" weather","offsets":{"from":240,"to":800},"p":0.9567},
		{"text":" forecast","offsets":{"from":850,"to":1460},"p":0.9966},
		{"text":" predicts","offsets":{"from":1460,"to":2100},"p":0.8888},
		{"text":" heavy","offsets":{"from":2110,"to":2500},"p":0.9888},
		{"text":"\n","offsets":{"from":2500,"to":2510},"p":0.99},
		{"text":" rain","offsets":{"from":2510,"to":2830},"p":0.9969},
		{"text":" tomorrow","offsets":{"from":2830,"to":3100},"p":0.9979},
		{"text":"<|endoftext|>","offsets":{"from":3510,"to":3510},"p":0.8357}
	]}]}`)
	transcript, hyp, err := parseWhisperJSON(data)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if transcript != "The weather forecast predicts heavy rain tomorrow" {
		t.Fatalf("展示用原文不该带特殊 token: %q", transcript)
	}
	got := make([]string, 0, len(hyp))
	for _, h := range hyp {
		got = append(got, h.Word)
	}
	want := []string{"the", "weather", "forecast", "predicts", "heavy", "rain", "tomorrow"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("词序列 = %v，期望 %v", got, want)
	}
	target := "The weather forecast predicts heavy rain tomorrow"
	sc := scoreSpeakingText(target, transcript, hyp, 3.5)
	if sc.Accuracy != 100 || sc.Completeness != 100 {
		t.Fatalf("读对整句不该被特殊 token 扣分: acc=%.1f completeness=%.1f words=%+v",
			sc.Accuracy, sc.Completeness, sc.Words)
	}
	for _, w := range sc.Words {
		if w.Status != "match" {
			t.Fatalf("逐词反馈应全部 match，实际 %+v", sc.Words)
		}
	}
	if len(sc.Extras) != 0 {
		t.Fatalf("不该有多词: %+v", sc.Extras)
	}
}

func TestScoreSpeakingFeedbackCapsExtras(t *testing.T) {
	target := strings.Repeat("alpha beta gamma ", 30) // 90 词
	hyp := target + strings.Repeat(" extra", speakMaxExtraWords+40)
	sc := scoreSpeakingText(target, hyp, speakHypFromText(hyp), 40)
	if len(sc.Words) > speakMaxWordFeedback {
		t.Fatalf("逐词反馈未夹紧: %d", len(sc.Words))
	}
	if len(sc.Extras) > speakMaxExtraWords {
		t.Fatalf("多词列表未夹紧: %d", len(sc.Extras))
	}
	if sc.Overall < 0 || sc.Overall > 100 {
		t.Fatalf("总分越界: %.1f", sc.Overall)
	}
}
