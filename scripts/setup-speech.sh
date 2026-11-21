#!/usr/bin/env bash
#
# setup-speech.sh —— 给 CourseHub 装上「英语口语跟读自动打分」需要的本地引擎
#
#   1) 从源码编译 whisper.cpp 的 whisper-cli（Release，关掉 GGML_NATIVE，避免换机器就 ILLEGAL INSTR）
#   2) 下载 ggml 英文小模型并校验 SHA256
#   3) 产物落到 数据目录/asr/，主服务默认就在这里找，不用额外配环境变量
#
# 用法：
#   scripts/setup-speech.sh                     # 装到 ./data/asr/
#   DATA_DIR=/var/lib/coursehub scripts/setup-speech.sh
#   SPEECH_MODEL=base.en-q5_1 scripts/setup-speech.sh
#   FORCE_BUILD=1 scripts/setup-speech.sh       # 已有二进制也重新编译
#
# 重要：编译产物只能在本机同架构 + 同 C 库上运行。
#   - 服务跑在 Alpine（musl）容器里 → 请在 Alpine 里构建，或直接用 Dockerfile.speech 叠一层
#   - 宿主机是 Debian/Ubuntu（glibc）+ systemd 跑二进制 → 直接在宿主机跑本脚本即可
#   把 glibc 编译的 whisper-cli 塞进 Alpine 容器会报「No such file or directory」，
#   那是动态链接器缺失，不是文件没找到。
#
set -eu

DATA_DIR="${DATA_DIR:-./data}"
ASR_DIR="$DATA_DIR/asr"
WHISPER_REF="${WHISPER_REF:-aba02defd6bb6ff5de63721c21e3456645c153e2}" # v1.9.5
WHISPER_REPO="${WHISPER_REPO:-https://github.com/ggml-org/whisper.cpp}"
SPEECH_MODEL="${SPEECH_MODEL:-tiny.en-q5_1}"
HF_BASE="${HF_BASE:-https://huggingface.co/ggerganov/whisper.cpp/resolve/main}"
BUILD_JOBS="${BUILD_JOBS:-2}"
FORCE_BUILD="${FORCE_BUILD:-0}"

# 模型名 → 文件名 / 下载地址 / SHA256（只收录实测校验过的英文小模型）
model_file() {
  case "$1" in
    tiny.en-q5_1) echo "ggml-tiny.en-q5_1.bin" ;;
    base.en-q5_1) echo "ggml-base.en-q5_1.bin" ;;
    *) echo "ggml-$1.bin" ;;
  esac
}
model_sha() {
  case "$1" in
    tiny.en-q5_1) echo "c77c5766f1cef09b6b7d47f21b546cbddd4157886b3b5d6d4f709e91e66c7c2b" ;;
    base.en-q5_1) echo "4baf70dd0d7c4247ba2b81fafd9c01005ac77c2f9ef064e00dcf195d0e2fdd2f" ;;
    *) echo "${SPEECH_MODEL_SHA256:-}" ;;
  esac
}

say() { printf '\033[1;36m==\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m!!\033[0m %s\n' "$*" >&2; exit 1; }

need() {
  command -v "$1" >/dev/null 2>&1 || die "缺少命令 $1，请先安装（Debian/Ubuntu：apt install -y git cmake build-essential curl；Alpine：apk add git cmake build-base curl）"
}

# ---------- 依赖检查 ----------
need curl
need cmake
need git
command -v cc >/dev/null 2>&1 || command -v gcc >/dev/null 2>&1 || command -v clang >/dev/null 2>&1 \
  || die "没有 C 编译器（apt install build-essential / apk add build-base）"

mkdir -p "$ASR_DIR"

# ---------- 1. 编译 whisper-cli ----------
CLI="$ASR_DIR/whisper-cli"
if [ -x "$CLI" ] && [ "$FORCE_BUILD" != "1" ]; then
  say "已存在 $CLI（FORCE_BUILD=1 可重新编译）"
else
  TMP="$(mktemp -d "${TMPDIR:-/tmp}/whisper-build.XXXXXX")"
  trap 'rm -rf "$TMP"' EXIT
  URL="$WHISPER_REPO/archive/$WHISPER_REF.tar.gz"
  say "下载 whisper.cpp $WHISPER_REF"
  curl -fL --retry 3 -o "$TMP/src.tar.gz" "$URL" || die "下载失败：$URL（可设 WHISPER_REPO 换成镜像地址）"
  tar -xzf "$TMP/src.tar.gz" -C "$TMP"
  SRC="$(find "$TMP" -maxdepth 1 -type d -name 'whisper.cpp-*' | head -n 1)"
  [ -n "$SRC" ] || die "解压后找不到源码目录"

  ARCH="$(uname -m)"
  NATIVE_FLAGS=""
  # x86-64-v2 是 SSE4.2/AVX 的保守基线，2010 年后的机器都支持；
  # arm64 交给 ggml 自己的默认（NEON），加 -march 反而容易在别的机器上崩
  if [ "$ARCH" = "x86_64" ]; then
    NATIVE_FLAGS="-march=x86-64-v2"
  fi

  say "编译 whisper-cli（Release / GGML_NATIVE=OFF / $BUILD_JOBS 并发${NATIVE_FLAGS:+ / $NATIVE_FLAGS}）"
  cmake -S "$SRC" -B "$TMP/build" -DCMAKE_BUILD_TYPE=Release -DGGML_NATIVE=OFF \
    -DBUILD_SHARED_LIBS=OFF -DCMAKE_C_FLAGS="$NATIVE_FLAGS" -DCMAKE_CXX_FLAGS="$NATIVE_FLAGS" >/dev/null \
    || die "cmake 配置失败"
  cmake --build "$TMP/build" --target whisper-cli -j "$BUILD_JOBS" || die "编译失败"
  BIN="$TMP/build/bin/whisper-cli"
  [ -x "$BIN" ] || BIN="$(find "$TMP/build" -type f -name whisper-cli | head -n 1)"
  [ -n "$BIN" ] && [ -x "$BIN" ] || die "编译完成但没找到 whisper-cli 可执行文件"
  install -m 0755 "$BIN" "$CLI"
  say "已安装 $CLI"
fi

# ---------- 2. 模型 ----------
MODEL="$(model_file "$SPEECH_MODEL")"
MODEL_PATH="$ASR_DIR/$MODEL"
SHA="$(model_sha "$SPEECH_MODEL")"
if [ -f "$MODEL_PATH" ] && [ "$(wc -c <"$MODEL_PATH")" -gt 1048576 ] && [ "${FORCE_MODEL:-0}" != "1" ]; then
  say "已存在模型 $MODEL_PATH"
else
  URL="$HF_BASE/$MODEL"
  say "下载模型 $MODEL（约 30~90MB）"
  curl -fL --retry 3 -o "$MODEL_PATH.part" "$URL" || die "下载失败：$URL（离线环境请手工放置该文件）"
  if [ -n "$SHA" ]; then
    if command -v sha256sum >/dev/null 2>&1; then
      GOT="$(sha256sum "$MODEL_PATH.part" | awk '{print $1}')"
    elif command -v shasum >/dev/null 2>&1; then
      GOT="$(shasum -a 256 "$MODEL_PATH.part" | awk '{print $1}')"
    else
      die "本机没有 sha256sum / shasum，无法校验模型哈希"
    fi
    [ "$GOT" = "$SHA" ] || { rm -f "$MODEL_PATH.part"; die "模型 SHA256 不匹配（期望 $SHA，实际 $GOT），已删除下载文件"; }
    say "SHA256 校验通过"
  else
    say "未配置该模型的 SHA256，跳过校验（建议用 SPEECH_MODEL_SHA256=<哈希> 显式指定）"
  fi
  mv "$MODEL_PATH.part" "$MODEL_PATH"
  chmod 0644 "$MODEL_PATH"
fi

# ---------- 3. ffmpeg ----------
FF="${FFMPEG_PATH:-ffmpeg}"
if command -v "$FF" >/dev/null 2>&1 || [ -x "$FF" ]; then
  say "ffmpeg 就绪：$(command -v "$FF" || echo "$FF")"
else
  say "警告：没找到 ffmpeg（学员录音是 webm/m4a，评分前必须转成 16k wav）。请安装 ffmpeg 或设置 FFMPEG_PATH"
fi
FP="$(dirname "$(command -v "$FF" 2>/dev/null || echo /usr/bin/ffmpeg)")/ffprobe"
if ! command -v ffprobe >/dev/null 2>&1 && [ ! -x "$FP" ]; then
  say "警告：没找到 ffprobe（用于校验录音时长），请确认 ffmpeg 安装包带了它"
fi

cat <<EOF

完成。主服务默认就会用下面两个路径（重启进程即生效）：
  WHISPER_CLI_PATH=$ASR_DIR/whisper-cli
  WHISPER_MODEL_PATH=$ASR_DIR/$MODEL

如果服务跑在容器里、数据目录不是宿主机这份 ./data，请显式导出：
  WHISPER_CLI_PATH / WHISPER_MODEL_PATH（挂载路径），或改用 Dockerfile.speech 自带引擎。

自检（登录后）：
  curl -s -b "cookie: 你的会话" http://127.0.0.1:8080/api/speaking/status
  → "enabled": true 表示自动评分已开启
EOF
