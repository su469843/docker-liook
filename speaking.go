package main

// 英语口语跟读：本地 whisper.cpp 引擎接入与状态查询
//
// 设计要点：
//   - 主服务保持纯 Go（CGO_ENABLED=0）：ASR 通过 exec 按需调用 whisper-cli，
//     空闲时不占任何内存，符合「小机器 + 单容器」的部署理念；
//   - 默认不内置 ASR（Alpine/musl 下 whisper 峰值内存约 4 倍），配置不齐时
//     status 返回 enabled=false，口语题自动退化为「老师批改」，不影响其它功能；
//   - 一律用 exec.CommandContext 直接传参数，不经过 shell；临时目录 0700 且用完即删；
//   - 并发用包级信号量限住（默认 1），避免小机器上多个学员同时评分把内存打爆。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// speakErrDisabled 服务端没配置 ASR（handler 转 503）
var (
	errSpeakDisabled = errors.New("服务端未配置口语评分")
	errSpeakTimeout  = errors.New("口语评分超时")
	errSpeakTooLong  = errors.New("录音太长")
)

const (
	speakMaxJSONBytes  = 8 << 20 // whisper 输出 JSON 上限
	speakMaxAudioBytes = 25 << 20
	speakStderrKeep    = 800 // 日志里保留的 stderr 尾部长度
)

var speakSem chan struct{}
var speakSemOnce sync.Once

type speakSettings struct {
	Enabled     bool
	Reason      string
	CLI         string
	Model       string
	FFmpeg      string
	FFprobe     string
	Threads     int
	Timeout     int // 秒
	MaxSec      int // 学员录音上限（秒）
	Concurrency int
	ModelName   string
}

// speakSlots 包级并发闸：模式参考 media.go 的 transcodeSem
func speakSlots(n int) chan struct{} {
	speakSemOnce.Do(func() {
		if n <= 0 {
			n = 1
		}
		if n > 4 {
			n = 4 // 小机器上再高也没有意义
		}
		speakSem = make(chan struct{}, n)
	})
	return speakSem
}

// findOnPath 先看绝对路径，再退回 PATH 查找
func findOnPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) || strings.ContainsRune(p, os.PathSeparator) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
		if abs, err := exec.LookPath(p); err == nil {
			return abs
		}
		return ""
	}
	if abs, err := exec.LookPath(p); err == nil {
		return abs
	}
	return ""
}

// loadSpeakSettings 读取口语评分配置。全部走环境变量，不改 config.go 的字段结构。
func loadSpeakSettings(dataDir string) speakSettings {
	s := speakSettings{
		Threads:     getenvInt("WHISPER_THREADS", 2),
		Timeout:     getenvInt("WHISPER_TIMEOUT", 60),
		MaxSec:      getenvInt("SPEAKING_MAX_SECONDS", 60),
		Concurrency: getenvInt("SPEAKING_CONCURRENCY", 1),
	}
	if s.Threads < 1 || s.Threads > 16 {
		s.Threads = 2
	}
	if s.Timeout < 5 || s.Timeout > 600 {
		s.Timeout = 60
	}
	if s.MaxSec < 5 || s.MaxSec > 180 {
		s.MaxSec = 60
	}
	if s.Concurrency < 1 || s.Concurrency > 8 {
		s.Concurrency = 1
	}
	cliEnv := strings.TrimSpace(os.Getenv("WHISPER_CLI_PATH"))
	if cliEnv == "" {
		cliEnv = filepath.Join(dataDir, "asr", "whisper-cli")
	}
	s.CLI = findOnPath(cliEnv)
	if s.CLI == "" {
		s.CLI = findOnPath("whisper-cli") // 也允许直接装在 PATH 里
	}
	modelEnv := strings.TrimSpace(os.Getenv("WHISPER_MODEL_PATH"))
	if modelEnv == "" {
		modelEnv = filepath.Join(dataDir, "asr", "ggml-tiny.en-q5_1.bin")
	}
	if st, err := os.Stat(modelEnv); err == nil && !st.IsDir() && st.Size() > 1<<20 {
		s.Model = modelEnv
		s.ModelName = speakModelLabel(filepath.Base(modelEnv))
	}
	s.FFmpeg = findOnPath(getenv("FFMPEG_PATH", "ffmpeg"))
	s.FFprobe = speakFFprobePath(s.FFmpeg)
	switch {
	case s.CLI == "":
		s.Reason = "未找到 whisper-cli（可执行 scripts/setup-speech.sh 或设 WHISPER_CLI_PATH）"
	case s.Model == "":
		s.Reason = "未找到 whisper 模型文件（设 WHISPER_MODEL_PATH）"
	case s.FFmpeg == "":
		s.Reason = "未找到 ffmpeg（webm 录音需转码为 wav）"
	case s.FFprobe == "":
		s.Reason = "未找到 ffprobe（无法校验录音时长）"
	default:
		s.Enabled = true
		s.Reason = ""
	}
	return s
}

// speakTempPaths 临时目录里的两个文件路径：源录音与转码产物。
// 名字必须不同——学员上传的本来就是 wav 时（扩展名原样带进来），
// 若两边都叫 in.wav，ffmpeg 会拒绝「Output same as Input」直接失败。
func speakTempPaths(dir, key string) (src, wav string) {
	return filepath.Join(dir, "src"+speakSafeExt(key)), filepath.Join(dir, "in.wav")
}

// speakSafeExt 只保留白名单形式的扩展名（key 已由 practiceFileKeyParts 校验过），
// 避免任何意外字符进入临时文件路径。
func speakSafeExt(key string) string {
	ext := strings.ToLower(filepath.Ext(key))
	if !speakExtRe.MatchString(ext) {
		return ".bin"
	}
	return ext
}

var speakExtRe = regexp.MustCompile(`^\.[a-z0-9]{2,5}$`)

// speakFFprobePath ffprobe 优先取 ffmpeg 同目录，其次 PATH
func speakFFprobePath(ffmpeg string) string {
	if ffmpeg != "" {
		if p := filepath.Join(filepath.Dir(ffmpeg), "ffprobe"); findOnPath(p) != "" {
			return p
		}
	}
	return findOnPath("ffprobe")
}

// speakModelLabel 从文件名里提取可读的模型名（不暴露路径）：ggml-tiny.en-q5_1.bin → tiny.en
func speakModelLabel(base string) string {
	s := strings.TrimSuffix(base, ".bin")
	s = strings.TrimPrefix(s, "ggml-")
	if i := strings.LastIndex(s, "-q"); i > 0 {
		s = s[:i]
	}
	if s == "" {
		return "tiny.en"
	}
	return s
}

// settings 惰性取当前配置（每次 status/评分调用重新探测，改了环境变量重启即生效）
func (a *API) speakSettings() speakSettings {
	return loadSpeakSettings(a.cfg.DataDir)
}

// speakTimeout 在 ctx 剩余时间内再夹一层：交卷补评有总预算，不能让一题吃满
func speakTimeout(ctx context.Context, conf speakSettings) (context.Context, context.CancelFunc, error) {
	left := time.Duration(conf.Timeout) * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if remain := time.Until(dl); remain < left {
			left = remain
		}
	}
	if left < 3*time.Second {
		return nil, nil, errSpeakTimeout
	}
	tctx, cancel := context.WithTimeout(ctx, left)
	return tctx, cancel, nil
}

// runSpeakCmd 执行外部命令，收集 stdout / stderr 尾部，超时归一化为 errSpeakTimeout
func runSpeakCmd(ctx context.Context, name string, args []string, maxOut int) ([]byte, error) {
	var out bytes.Buffer
	var errb bytes.Buffer
	if maxOut > 0 {
		out.Grow(1024)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, errSpeakTimeout
	}
	if err != nil {
		tail := strings.TrimSpace(errb.String())
		if len(tail) > speakStderrKeep {
			tail = tail[len(tail)-speakStderrKeep:]
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("%w: %s", err, tail)
		}
		return nil, err
	}
	if maxOut > 0 && out.Len() > maxOut {
		return nil, fmt.Errorf("输出过大")
	}
	return out.Bytes(), nil
}

// scoreSpeakingFile 对一段已上传的录音评分：转码 → 校验时长 → whisper → 打分。
// target 必须来自数据库（题干），不接受前端传入的文本。
func (a *API) scoreSpeakingFile(ctx context.Context, key, target string) (*SpeakingScore, error) {
	conf := a.speakSettings()
	if !conf.Enabled {
		return nil, errSpeakDisabled
	}
	if strings.TrimSpace(target) == "" {
		return nil, fmt.Errorf("跟读文本为空")
	}
	slots := speakSlots(conf.Concurrency)
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return nil, errSpeakTimeout
	}

	runCtx, cancel, err := speakTimeout(ctx, conf)
	if err != nil {
		return nil, err
	}
	defer cancel()

	tmpRoot := filepath.Join(a.cfg.DataDir, "tmp-speak")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(tmpRoot, "s") // MkdirTemp 默认 0700
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	rc, err := a.stg().Get(runCtx, key)
	if err != nil {
		return nil, fmt.Errorf("读取录音失败")
	}
	src, wav := speakTempPaths(dir, key)
	dst, err := os.OpenFile(src, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		rc.Close()
		return nil, err
	}
	n, cpErr := io.Copy(dst, io.LimitReader(rc, speakMaxAudioBytes+1))
	dst.Close()
	rc.Close()
	if cpErr != nil || n > speakMaxAudioBytes {
		return nil, fmt.Errorf("录音读取失败或过大")
	}

	// 源文件时长（webm 常常没有时长头，探不到就跳过，转码后再判）
	if d, e := a.speakProbeDuration(runCtx, conf.FFprobe, src); e == nil && d > float64(conf.MaxSec) {
		return nil, fmt.Errorf("%w: %.1f 秒", errSpeakTooLong, d)
	}

	if _, err := runSpeakCmd(runCtx, conf.FFmpeg, []string{
		"-y", "-hide_banner", "-nostdin", "-loglevel", "error", "-i", src,
		"-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav,
	}, 0); err != nil {
		return nil, fmt.Errorf("音频转码失败: %w", err)
	}
	dur, err := a.speakProbeDuration(runCtx, conf.FFprobe, wav)
	if err != nil {
		return nil, err
	}
	if dur > float64(conf.MaxSec) {
		return nil, fmt.Errorf("%w: %.1f 秒", errSpeakTooLong, dur)
	}
	if dur < 0.4 {
		return &SpeakingScore{
			Target: trimText(target, 500), Recognized: false,
			Message: "没听清，请靠近麦克风、在安静环境重录",
		}, nil
	}

	prefix := filepath.Join(dir, "out")
	prompt := trimText(target, 500)
	args := []string{
		"-m", conf.Model, "-f", wav, "-l", "en",
		"-t", strconv.Itoa(conf.Threads), "-np", "-ojf", "-of", prefix,
		"--prompt", prompt,
	}
	if _, err := runSpeakCmd(runCtx, conf.CLI, args, 0); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(prefix + ".json")
	if err != nil {
		return nil, fmt.Errorf("识别结果读取失败")
	}
	if len(data) > speakMaxJSONBytes {
		return nil, fmt.Errorf("识别结果过大")
	}
	transcript, hyp, err := parseWhisperJSON(data)
	if err != nil {
		return nil, fmt.Errorf("识别结果解析失败")
	}
	sc := scoreSpeakingText(prompt, transcript, hyp, dur)
	sc.Model = conf.ModelName
	normalizeSpeakingWords(sc)
	return sc, nil
}

// speakProbeDuration ffprobe 取秒数
func (a *API) speakProbeDuration(ctx context.Context, ffprobe, path string) (float64, error) {
	if ffprobe == "" {
		return 0, errSpeakDisabled
	}
	out, err := runSpeakCmd(ctx, ffprobe, []string{
		"-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path,
	}, 4096)
	if err != nil {
		return 0, err
	}
	d, e := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if e != nil || d <= 0 || d > 36000 {
		return 0, fmt.Errorf("无法获取录音时长")
	}
	return d, nil
}
