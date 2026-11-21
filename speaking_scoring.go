package main

// 英语口语跟读自动评分：文本归一化 + 词级对齐 + 四项分数 + whisper JSON 解析
//
// 只依赖 whisper.cpp 的 JSON 输出（词序列 + token 概率 + 词级毫秒时间戳），
// 全部为纯函数，不涉及 IO / 数据库，便于单测与后续调参。
//
// 四项分数（0-100）含义：
//   accuracy      内容准确度：与目标文本的词级差异（替换 / 缺词 / 多词）
//   completeness  完整度：目标文本中被真正读出来的词占比
//   clarity       清晰度（参考）：识别置信度的弱代理——不是音素级发音评估
//   fluency       流利度：语速（WPM）与停顿分布
//
// 已知局限（写进 UI 文案，不做夸大）：
//   - 没有音素级 GOP 强制对齐，clarity 只反映「识别得有多确信」，
//     受口音、背景噪声、模型大小影响，仅供参考；
//   - whisper 在音频与目标文本完全不匹配时可能幻觉循环，靠 recognized 标记拦下来。

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// ---------------- 数据结构 ----------------

// SpeakingWord 目标文本中一个词的反馈
type SpeakingWord struct {
	Target     string  `json:"target"`
	Heard      string  `json:"heard,omitempty"`
	Status     string  `json:"status"` // match | sub | miss
	Confidence float64 `json:"confidence,omitempty"`
}

// SpeakWord 归一化后的一个词，带识别置信度与毫秒时间戳（目标文本侧为零值）
type SpeakWord struct {
	Word string
	P    float64 // token 概率（同一词的多个 BPE token 取最小值）；无数据时为 1
	From int64   // 起始毫秒
	To   int64   // 结束毫秒
}

// speakAlignOp 对齐轨迹上的一步
type speakAlignOp struct {
	Kind byte // 'M' 匹配 | 'S' 替换 | 'D' 缺词 | 'I' 多词
	Ref  int  // 目标词下标，'I' 时为 -1
	Hyp  int  // 识别词下标，'D' 时为 -1
}

// 反馈列表上限：避免 200 题 × 长句把提交响应撑得过大（完整结果仍保存在 speaking_scores.detail）
const (
	speakMaxWordFeedback = 200
	speakMaxExtraWords   = 50
	speakMaxTargetChars  = 500 // 老师填写的跟读文本上限（约 70 词，足够一句长句）
)

// speakHasEnglish 跟读文本里是否含英文字母：老师误填中文题时提前拦住，
// 否则 whisper 只能硬猜，分数没有意义。
func speakHasEnglish(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

// ---------------- 文本归一化 ----------------

// speakQuoteMap 弯引号 / 特殊空白 → 直引号、空格（whisper 常输出弯引号）
var speakQuoteMap = strings.NewReplacer(
	"\u2019", "'", "\u2018", "'", "\u201c", `"`, "\u201d", `"`,
	"\u00a0", " ", "\u2009", " ", "\u202f", " ", "\u2013", " ", "\u2014", " ",
	"\u2026", " ", "\u00ad", "",
)

// speakContractions 常见缩写展开：目标文本与识别结果都走同一套，才能对齐
var speakContractions = [][2]string{
	{"would've", "would have"}, {"should've", "should have"}, {"could've", "could have"},
	{"might've", "might have"}, {"must've", "must have"}, {"o'clock", "of the clock"},
	{"it's", "it is"}, {"that's", "that is"}, {"there's", "there is"}, {"here's", "here is"},
	{"what's", "what is"}, {"who's", "who is"}, {"when's", "when is"}, {"where's", "where is"},
	{"how's", "how is"}, {"let's", "let us"}, {"ne'er", "never"}, {"e'er", "ever"},
	{"i'm", "i am"}, {"i'll", "i will"}, {"i've", "i have"}, {"i'd", "i would"},
	{"you're", "you are"}, {"you'll", "you will"}, {"you've", "you have"}, {"you'd", "you would"},
	{"he's", "he is"}, {"he'll", "he will"}, {"he'd", "he would"},
	{"she's", "she is"}, {"she'll", "she will"}, {"she'd", "she would"},
	{"it'll", "it will"}, {"we're", "we are"}, {"we'll", "we will"}, {"we've", "we have"},
	{"they're", "they are"}, {"they'll", "they will"}, {"they've", "they have"},
	{"don't", "do not"}, {"doesn't", "does not"}, {"didn't", "did not"},
	{"can't", "cannot"}, {"won't", "will not"}, {"shan't", "shall not"},
	{"isn't", "is not"}, {"aren't", "are not"}, {"wasn't", "was not"}, {"weren't", "were not"},
	{"haven't", "have not"}, {"hasn't", "has not"}, {"hadn't", "had not"},
	{"wouldn't", "would not"}, {"shouldn't", "should not"}, {"couldn't", "could not"},
	{"mustn't", "must not"}, {"mightn't", "might not"}, {"needn't", "need not"},
	{"daren't", "dare not"},
}

// speakCutMap 连字符 / 斜杠按词切开，撇号直接去掉（缩写已先展开）
var speakCutMap = strings.NewReplacer("-", " ", "/", " ", "_", " ", "\\", " ", "'", "")

// speakNumberWords 0-20 数字转英文词：whisper 倾向输出阿拉伯数字，朗读文本常写单词
var speakNumberWords = []string{
	"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten",
	"eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen",
	"nineteen", "twenty",
}

// speakStopWords 弱读功能词：算 clarity 时跳过（识别置信度低不等于读得差）
var speakStopWords = map[string]bool{
	"the": true, "a": true, "an": true, "of": true, "and": true, "to": true, "in": true,
	"on": true, "at": true, "is": true, "are": true, "was": true, "were": true, "be": true,
	"been": true, "being": true, "do": true, "does": true, "did": true, "it": true, "its": true,
	"this": true, "that": true, "these": true, "those": true, "for": true, "with": true,
	"as": true, "by": true, "from": true, "or": true, "but": true, "not": true, "so": true,
	"if": true, "then": true, "than": true, "too": true, "can": true, "will": true,
	"would": true, "should": true, "could": true, "have": true, "has": true, "had": true,
	"i": true, "you": true, "he": true, "she": true, "we": true, "they": true, "me": true,
	"my": true, "your": true, "his": true, "her": true, "our": true, "their": true,
	"am": true, "there": true, "here": true,
}

func expandSpeakContractions(s string) string {
	for {
		changed := false
		for _, c := range speakContractions {
			if strings.Contains(s, c[0]) {
				s = strings.ReplaceAll(s, c[0], c[1])
				changed = true
			}
		}
		if !changed {
			return s
		}
	}
}

func isSpeakAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// speakNormalizeField 把一个原始词（可能带标点、连字符、缩写）规范成 0..k 个词
func speakNormalizeField(field string) []string {
	parts := strings.Fields(speakCutMap.Replace(field))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		var b strings.Builder
		for _, r := range strings.ToLower(p) {
			if isSpeakAlnum(r) {
				b.WriteRune(r)
			}
		}
		w := b.String()
		if w == "" {
			continue
		}
		if n, err := strconv.Atoi(w); err == nil && n >= 0 && n < len(speakNumberWords) {
			w = speakNumberWords[n]
		}
		out = append(out, w)
	}
	return out
}

type speakRawUnit struct {
	raw   string
	words []string
}

// splitSpeakingRawText 归一化并按「原始 token」分组：一个 token 展开成多个词时保持相邻
func splitSpeakingRawText(s string) []speakRawUnit {
	t := expandSpeakContractions(strings.ToLower(speakQuoteMap.Replace(strings.TrimSpace(s))))
	out := make([]speakRawUnit, 0, 16)
	for _, f := range strings.Fields(t) {
		if ws := speakNormalizeField(f); len(ws) > 0 {
			out = append(out, speakRawUnit{raw: f, words: ws})
		}
	}
	return out
}

// normalizeSpeakingText 归一化并分词（大小写、弯引号、缩写、连字符、0-20 数字、标点）
func normalizeSpeakingText(s string) []SpeakWord {
	units := splitSpeakingRawText(s)
	out := make([]SpeakWord, 0, len(units))
	for _, u := range units {
		for _, w := range u.words {
			out = append(out, SpeakWord{Word: w})
		}
	}
	return out
}

// ---------------- 词级对齐（Needleman-Wunsch，单位代价） ----------------

// alignSpeakingWords 全局对齐：match 0 / sub 1 / del 1 / ins 1，带回溯
func alignSpeakingWords(ref, hyp []SpeakWord) []speakAlignOp {
	n, m := len(ref), len(hyp)
	if n == 0 && m == 0 {
		return nil
	}
	w := m + 1
	d := make([]int, (n+1)*w)
	for i := 1; i <= n; i++ {
		d[i*w] = i
	}
	for j := 1; j <= m; j++ {
		d[j] = j
	}
	for i := 1; i <= n; i++ {
		for j := 1; j <= m; j++ {
			sub := d[(i-1)*w+j-1]
			if ref[i-1].Word != hyp[j-1].Word {
				sub++
			}
			v := sub
			if del := d[(i-1)*w+j] + 1; del < v {
				v = del
			}
			if ins := d[i*w+j-1] + 1; ins < v {
				v = ins
			}
			d[i*w+j] = v
		}
	}
	ops := make([]speakAlignOp, 0, n+m)
	for i, j := n, m; i > 0 || j > 0; {
		if i > 0 && j > 0 {
			c := 0
			if ref[i-1].Word != hyp[j-1].Word {
				c = 1
			}
			if d[i*w+j] == d[(i-1)*w+(j-1)]+c {
				if c == 0 {
					ops = append(ops, speakAlignOp{Kind: 'M', Ref: i - 1, Hyp: j - 1})
				} else {
					ops = append(ops, speakAlignOp{Kind: 'S', Ref: i - 1, Hyp: j - 1})
				}
				i--
				j--
				continue
			}
		}
		if i > 0 && d[i*w+j] == d[(i-1)*w+j]+1 {
			ops = append(ops, speakAlignOp{Kind: 'D', Ref: i - 1, Hyp: -1})
			i--
			continue
		}
		ops = append(ops, speakAlignOp{Kind: 'I', Ref: -1, Hyp: j - 1})
		j--
	}
	for l, r := 0, len(ops)-1; l < r; l, r = l+1, r-1 {
		ops[l], ops[r] = ops[r], ops[l]
	}
	return ops
}

// ---------------- 分数计算 ----------------

func clipScore(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func round1(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*10) / 10
}

// speakHasRepetitionLoop 同一 trigram 重复 >=3 次：whisper 幻觉循环的典型特征
func speakHasRepetitionLoop(words []string) bool {
	if len(words) < 9 {
		return false
	}
	seen := map[string]int{}
	for i := 0; i+3 <= len(words); i++ {
		key := words[i] + " " + words[i+1] + " " + words[i+2]
		seen[key]++
		if seen[key] >= 3 {
			return true
		}
	}
	return false
}

// speakClarity 清晰度（参考）：匹配上的实义词置信度均值 + 低置信词占比
func speakClarity(ps []float64) float64 {
	if len(ps) == 0 {
		return 70 // 没有可用词（全是功能词 / 极短文本）→ 中性分，不惩罚
	}
	var sum float64
	low := 0
	for _, p := range ps {
		sum += p
		if p < 0.5 {
			low++
		}
	}
	mean := sum / float64(len(ps))
	score := clipScore(100 * (mean - 0.50) / 0.42)
	score -= 25 * float64(low) / float64(len(ps))
	return clipScore(score)
}

// speakFluency 流利度：语速（WPM）+ 词间停顿。duration<=0 视为未知，给中性 70。
func speakFluency(hyp []SpeakWord, duration float64) (score, wpm float64) {
	if duration <= 0 || len(hyp) == 0 {
		return 70, 0
	}
	wpm = float64(len(hyp)) / (duration / 60)
	penalty := 0.0
	switch {
	case wpm < 80:
		penalty += math.Min(35, (80-wpm)/40*35) // 80→0，40→35
	case wpm > 190:
		penalty += math.Min(25, (wpm-190)/60*25)
	}
	// 停顿：只用有真实时间戳的词（纯文本构造的数据全 0，不参与）
	timed := make([]SpeakWord, 0, len(hyp))
	for _, h := range hyp {
		if h.From > 0 || h.To > 0 {
			timed = append(timed, h)
		}
	}
	gaps, longGaps, longPauses := 0, 0, 0
	for i := 1; i < len(timed); i++ {
		gap := timed[i].From - timed[i-1].To
		if gap <= 0 {
			continue
		}
		gaps++
		if gap > 250 {
			longGaps++
		}
		if gap >= 800 {
			longPauses++
		}
	}
	if gaps > 0 {
		penalty += math.Min(30, float64(longGaps)/float64(gaps)*60)
	}
	penalty += math.Min(20, float64(longPauses)*6)
	return clipScore(100 - penalty), round1(wpm)
}

// speakHypFromText 用纯文本构造识别侧词序列（单测与兜底：置信度视为已知、无时间戳）
func speakHypFromText(s string) []SpeakWord {
	ws := normalizeSpeakingText(s)
	for i := range ws {
		ws[i].P = 1
	}
	return ws
}

// scoreSpeakingText 汇总评分。target 为目标文本（DB 里的题干），transcript 为识别原文，
// hyp 为识别词（带置信度/时间戳），duration 为音频秒数。
func scoreSpeakingText(target, transcript string, hyp []SpeakWord, duration float64) *SpeakingScore {
	ref := normalizeSpeakingText(target)
	n := len(ref)
	sc := &SpeakingScore{
		Target:     trimText(target, 500),
		Transcript: trimText(transcript, 2000),
		Duration:   round1(duration),
		Clarity:    70,
		Fluency:    70,
	}
	if n == 0 {
		sc.Recognized = false
		sc.Clarity, sc.Fluency = 0, 0
		sc.Message = "没听清，请靠近麦克风、在安静环境重录"
		return sc
	}
	ops := alignSpeakingWords(ref, hyp)
	subs, dels, ins := 0, 0, 0
	for _, op := range ops {
		switch op.Kind {
		case 'S':
			subs++
		case 'D':
			dels++
		case 'I':
			ins++
		}
	}
	wer := float64(subs+dels+ins) / float64(n)
	sc.Accuracy = round1(clipScore(100 * math.Max(0, 1-wer)))
	sc.Completeness = round1(clipScore(100 * float64(n-dels) / float64(n)))
	flu, wpm := speakFluency(hyp, duration)
	sc.Fluency = round1(flu)
	sc.WPM = wpm

	// recognized：读得太少 / 差得太远 / 幻觉循环
	hypWords := make([]string, 0, len(hyp))
	for _, h := range hyp {
		hypWords = append(hypWords, h.Word)
	}
	refWords := make([]string, 0, n)
	for _, r := range ref {
		refWords = append(refWords, r.Word)
	}
	// 只有当目标文本本身没有这种重复时才判幻觉，否则会把「真的重复三遍的句子」误杀
	loop := speakHasRepetitionLoop(hypWords) && !speakHasRepetitionLoop(refWords)
	sc.Recognized = wer <= 0.8 && !loop
	if sc.Recognized {
		// clarity：只取匹配上的实义词（长度 >2、非停用词），并跳过第一个匹配词
		// —— 它紧跟 [_BEG_]，whisper 给的概率常常偏低，不代表读得差
		var ps []float64
		seenMatch := 0
		for _, op := range ops {
			if op.Kind != 'M' || op.Hyp < 0 || op.Hyp >= len(hyp) {
				continue
			}
			w := hyp[op.Hyp]
			if len(w.Word) <= 2 || speakStopWords[w.Word] {
				continue
			}
			seenMatch++
			if seenMatch == 1 {
				continue
			}
			p := w.P
			if p <= 0 || p > 1 {
				p = 1
			}
			ps = append(ps, p)
		}
		sc.Clarity = round1(speakClarity(ps))
	}
	if !sc.Recognized {
		// 没有识别到有效朗读时，对齐结果本身就不可信（可能整段是幻觉），
		// 四项分数一律归零：否则 detail 里会留下「完整度 100 但总分 0」这种
		// 自相矛盾的记录，老师在批改页看到会误判。
		sc.Accuracy, sc.Completeness, sc.Clarity, sc.Fluency, sc.WPM = 0, 0, 0, 0, 0
		sc.Message = "没听清，请靠近麦克风、在安静环境重录"
		return sc // Overall 保持 0
	}

	overall := 0.45*sc.Accuracy + 0.15*sc.Completeness + 0.20*sc.Clarity + 0.20*sc.Fluency
	if sc.Accuracy < 50 && overall > 50 {
		overall = 50 // 内容读错了，其余几项再高也不能及格
	}
	sc.Overall = round1(clipScore(overall))
	switch {
	case sc.Overall >= 90:
		sc.Message = "很棒！接近原声水平"
	case sc.Overall >= 75:
		sc.Message = "良好，个别词再读清楚一点会更好"
	case sc.Overall >= 60:
		sc.Message = "及格，建议再读一遍"
	default:
		sc.Message = "再试一次，先把每个词读完整"
	}

	words := make([]SpeakingWord, 0, min(n, speakMaxWordFeedback))
	for _, op := range ops {
		if op.Ref < 0 || op.Ref >= n || len(words) >= speakMaxWordFeedback {
			continue
		}
		item := SpeakingWord{Target: ref[op.Ref].Word}
		if op.Kind == 'D' || op.Hyp < 0 || op.Hyp >= len(hyp) {
			item.Status = "miss"
			words = append(words, item)
			continue
		}
		h := hyp[op.Hyp]
		if op.Kind == 'M' {
			item.Status = "match"
		} else {
			item.Status = "sub"
			item.Heard = h.Word
		}
		if h.P > 0 && h.P <= 1 {
			item.Confidence = math.Round(h.P*100) / 100
		}
		words = append(words, item)
	}
	sc.Words = words
	extras := make([]string, 0, 8)
	for _, op := range ops {
		if op.Kind == 'I' && op.Hyp >= 0 && op.Hyp < len(hyp) && len(extras) < speakMaxExtraWords {
			extras = append(extras, hyp[op.Hyp].Word)
		}
	}
	sc.Extras = extras
	return sc
}

// ---------------- whisper JSON 解析 ----------------

type whisperTok struct {
	Text    string  `json:"text"`
	P       float64 `json:"p"`
	Offsets struct {
		From int64 `json:"from"`
		To   int64 `json:"to"`
	} `json:"offsets"`
}

type whisperSeg struct {
	Text   string       `json:"text"`
	Tokens []whisperTok `json:"tokens"`
}

type whisperFull struct {
	Transcription []whisperSeg `json:"transcription"`
}

// speakSpecialTokenRe whisper 的特殊 token：沙箱实测两种形态都会出现——
// 方括号（"[_BEG_]"、"[00:00:01.400 --> 00:00:01.500]"）与尖括号（"<|endoftext|>"、"<|transcribe|>"）。
// 尖括号 token 不带前导空格，漏过滤就会被 BPE 逻辑粘到上一个词尾部，
// 把明明读对的最后一个词判成「读成了别的词」（实测：tomorrow 被拼成
// tomorrow + 结束标记的字母残留）。
var speakSpecialTokenRe = regexp.MustCompile(`^(\[[^\]]*\]|<\|[^<>|]*\|>)$`)

// speakSpecialAnyRe 段原文里混入的特殊 token，展示前抹掉
var speakSpecialAnyRe = regexp.MustCompile(`<\|[^<>|]*\|>|\[_[A-Za-z_]+\]`)

// isWhisperSpecialToken 过滤特殊 token、时间戳片段与纯标点
func isWhisperSpecialToken(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	if speakSpecialTokenRe.MatchString(s) {
		return true
	}
	if strings.Contains(s, "-->") {
		return true
	}
	// 不含字母也不含数字的 token（换行、单独一个标点）对词级对齐没有意义，
	// 更要紧的是不能让它粘到前一个词上。
	return !strings.ContainsFunc(s, isSpeakAlnum)
}

// parseWhisperJSON 解析 whisper -ojf 输出：整段原文 + 词级（BPE 拼回）置信度与毫秒时间戳。
// 词置信度取该词所有 token 概率的最小值。
func parseWhisperJSON(data []byte) (string, []SpeakWord, error) {
	var full whisperFull
	if err := json.Unmarshal(data, &full); err != nil {
		return "", nil, err
	}
	var texts []string
	units := make([]SpeakWord, 0, 32)
	for _, seg := range full.Transcription {
		if t := strings.TrimSpace(speakSpecialAnyRe.ReplaceAllString(seg.Text, " ")); t != "" {
			texts = append(texts, t)
		}
		for _, tk := range seg.Tokens {
			if isWhisperSpecialToken(tk.Text) {
				continue
			}
			p := tk.P
			if p <= 0 || p > 1 {
				p = 1 // 字段缺失或异常时按中性值，不让 clarity 崩到 0
			}
			// BPE：带空格前缀的是新词，否则拼到上一个词后面
			startsNew := len(units) == 0 || strings.HasPrefix(tk.Text, " ") || strings.HasPrefix(tk.Text, "\n")
			trimmed := strings.TrimSpace(tk.Text)
			if startsNew {
				units = append(units, SpeakWord{Word: trimmed, P: p, From: tk.Offsets.From, To: tk.Offsets.To})
				continue
			}
			last := &units[len(units)-1]
			last.Word += trimmed
			if p < last.P {
				last.P = p
			}
			if tk.Offsets.From > 0 && (last.From == 0 || tk.Offsets.From < last.From) {
				last.From = tk.Offsets.From
			}
			if tk.Offsets.To > last.To {
				last.To = tk.Offsets.To
			}
		}
	}
	hyp := make([]SpeakWord, 0, len(units))
	for _, u := range units {
		for _, unit := range splitSpeakingRawText(u.Word) {
			for _, w := range unit.words {
				hyp = append(hyp, SpeakWord{Word: w, P: u.P, From: u.From, To: u.To})
			}
		}
	}
	return strings.Join(texts, " "), hyp, nil
}
