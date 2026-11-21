<script setup>
// SpeakingQuestion：英语口语跟读题。
// answer 模式 = 学员录音 + 本地 whisper.cpp 即时评分；review 模式 = 成绩回看（学员 / 老师共用）。
// 评分引擎没配置时不发起请求，直接提示「交卷后由老师人工批改」，学员仍然可以录音交作业。
import { computed, ref, watch } from 'vue'
import { api } from '../api'
import { fmtDur } from '../format'
import { practiceFileUrl } from '../files'
import { hasEnglish, preload, speak } from '../tts'
import { toastErr } from '../ui'
import AudioRecorder from './AudioRecorder.vue'
import FormulaText from './FormulaText.vue'
import Icon from './Icon.vue'

const props = defineProps({
  practiceId: { type: [Number, String], required: true },
  question: { type: Object, required: true },
  // 作答内容就是一段录音的 key（v-model）
  modelValue: { type: String, default: '' },
  // 已有评分结果：交卷回看、老师批改时由父组件传进来
  speaking: { type: Object, default: null },
  // /api/speaking/status 的返回；null 视为未开启
  asr: { type: Object, default: null },
  mode: { type: String, default: 'answer' }, // answer | review | preview
  disabled: { type: Boolean, default: false }
})
const emit = defineEmits(['update:modelValue', 'scored', 'busy'])

const result = ref(props.speaking || null)
const scoring = ref(false)
const note = ref('')

watch(() => props.speaking, (v) => { result.value = v || null }, { immediate: true })
watch(() => props.question?.stem, (s) => { if (s) preload(s) }, { immediate: true })

const enabled = computed(() => !!props.asr?.enabled)
const maxSeconds = computed(() => Number(props.asr?.max_seconds || 60))
const passScore = computed(() => Number(props.asr?.pass_score ?? 60))
const fileUrl = computed(() => (props.modelValue ? practiceFileUrl(props.modelValue) : ''))
const busy = computed(() => scoring.value)
// 评分中 / 评分失败都要让父组件知道，避免「没跑完就交卷」把分数丢掉
watch(scoring, (v) => emit('busy', v))

const gradeText = computed(() => {
  const sc = result.value
  if (!sc) return ''
  if (!sc.recognized) return sc.message || '没听清，请重录'
  if (!sc.graded) return sc.message || '交给老师批改'
  const o = Number(sc.overall) || 0
  if (o >= 90) return '很棒！接近原声水平'
  if (o >= 75) return '良好，个别词再读清楚一点'
  if (o >= passScore.value) return '及格，建议再读一遍'
  return '再试一次，先把每个词读完整'
})

const barColor = computed(() => {
  const o = Number(result.value?.overall) || 0
  if (o >= 90) return '#12b886'
  if (o >= passScore.value) return '#4dabf7'
  if (o > 0) return '#f59f00'
  return '#e03131'
})

const wordRows = computed(() => (result.value && result.value.words) || [])
const extras = computed(() => (result.value && result.value.extras) || [])

async function onRecorded(meta) {
  emit('update:modelValue', meta.key)
  result.value = null
  note.value = ''
  if (!enabled.value) {
    note.value = '本次未开启自动评分，交卷后由老师人工批改'
    return
  }
  if (props.disabled) return
  scoring.value = true
  try {
    const sc = await api(`/api/practices/${props.practiceId}/speaking/score`, {
      method: 'POST',
      json: { question_id: props.question.id, file_key: meta.key }
    })
    result.value = sc
    emit('scored', sc)
    if (!sc.recognized) note.value = sc.message || '没听清，请在安静环境靠近麦克风重录'
  } catch (e) {
    // 评分失败不阻断学习流程：交卷时服务端会再补评一次，仍失败则转人工批改
    note.value = (e && e.message) || '评分失败，可直接交卷由老师批改'
    toastErr(e)
  } finally {
    scoring.value = false
  }
}

function clearRecording() {
  emit('update:modelValue', '')
  result.value = null
  note.value = ''
}
</script>

<template>
  <div class="speak-q">
    <!-- 跟读文本 -->
    <div class="speak-target">
      <FormulaText :text="question.stem" />
      <button v-if="hasEnglish(question.stem)" class="speak-btn" type="button" title="朗读示范"
        @click="speak(question.stem)">
        <Icon name="volume" :size="14" /> 示范
      </button>
    </div>
    <div v-if="mode === 'preview'" class="muted small" style="margin-top:6px">
      学员端会看到这段文字并录音跟读；{{ enabled ? '服务端已开启自动评分' : '服务端未开启自动评分，交卷后由你人工批改' }}。
    </div>

    <!-- 学员作答 -->
    <template v-else-if="mode === 'answer'">
      <div class="row" style="gap:8px;margin-top:8px;flex-wrap:wrap">
        <span class="badge-soft"><Icon name="mic" :size="12" /> 跟读后录音，最长 {{ maxSeconds }} 秒</span>
        <span v-if="!enabled" class="badge-soft">自动评分未开启 · 由老师批改</span>
      </div>

      <div v-if="!modelValue" style="margin-top:8px">
        <AudioRecorder :practice-id="practiceId" :max-seconds="maxSeconds" @uploaded="onRecorded" />
      </div>

      <div v-else class="speak-taken">
        <div class="row" style="gap:10px;flex-wrap:wrap">
          <audio :src="fileUrl" controls preload="metadata" style="flex:1;min-width:200px;max-width:420px"></audio>
          <span v-if="scoring" class="muted small"><Icon name="clock" :size="13" /> 正在识别评分…</span>
          <button v-if="!disabled" class="btn small ghost" :disabled="scoring" @click="clearRecording">
            <Icon name="refresh" :size="13" /> 重录
          </button>
        </div>
        <div v-if="scoring" class="speak-scanning"><span></span></div>

        <div v-if="result" class="speak-result">
          <div class="row" style="gap:10px;align-items:center;flex-wrap:wrap">
            <b class="speak-overall" :style="{ color: barColor }">{{ Number(result.overall || 0).toFixed(0) }}</b>
            <span class="muted small">/ 100</span>
            <span class="speak-grade">{{ gradeText }}</span>
          </div>

          <div v-if="result.recognized" class="speak-bars">
            <div class="bar-row">
              <span class="muted small">准确度</span>
              <div class="bar"><i :style="{ width: (result.accuracy || 0) + '%', background: barColor }"></i></div>
              <span class="muted small num">{{ Number(result.accuracy || 0).toFixed(0) }}</span>
            </div>
            <div class="bar-row">
              <span class="muted small">完整度</span>
              <div class="bar"><i :style="{ width: (result.completeness || 0) + '%' }"></i></div>
              <span class="muted small num">{{ Number(result.completeness || 0).toFixed(0) }}</span>
            </div>
            <div class="bar-row">
              <span class="muted small">流畅度</span>
              <div class="bar"><i :style="{ width: (result.fluency || 0) + '%' }"></i></div>
              <span class="muted small num">{{ Number(result.fluency || 0).toFixed(0) }}</span>
            </div>
            <div class="bar-row">
              <span class="muted small">清晰度<span class="ref-tag">参考</span></span>
              <div class="bar"><i :style="{ width: (result.clarity || 0) + '%' }"></i></div>
              <span class="muted small num">{{ Number(result.clarity || 0).toFixed(0) }}</span>
            </div>
            <div v-if="result.wpm" class="muted small">
              语速约 {{ Number(result.wpm).toFixed(0) }} 词/分 · 录音 {{ Number(result.duration || 0).toFixed(1) }} 秒
            </div>
          </div>

          <div class="muted small speak-disclaimer">评分基于本地语音识别，清晰度为参考，并非音素级发音测评。</div>
        <div v-if="wordRows.length" class="speak-words">
            <span v-for="(w, wi) in wordRows" :key="wi" class="speak-word" :class="w.status">
              {{ w.target }}<em v-if="w.status === 'sub'">{{ w.heard }}</em>
            </span>
          </div>
          <div v-if="extras.length" class="muted small" style="margin-top:6px">
            多读的词：{{ extras.join(' · ') }}
          </div>
          <div v-if="result.transcript" class="speak-heard">
            <span class="muted small">识别到的内容：</span>{{ result.transcript }}
          </div>
        </div>
        <div v-else-if="note" class="muted small" style="margin-top:8px">{{ note }}</div>
        <div v-else-if="scoring" class="muted small" style="margin-top:8px">
          正在本地识别，一般 1~5 秒
        </div>
      </div>
    </template>

    <!-- 成绩回看（学员 / 老师） -->
    <template v-else>
      <div v-if="fileUrl" style="margin-top:8px">
        <audio :src="fileUrl" controls preload="metadata" style="width:100%;max-width:420px"></audio>
        <div v-if="speaking && speaking.duration" class="muted small">时长 {{ fmtDur(speaking.duration) }}</div>
      </div>
      <div v-else class="muted small" style="margin-top:8px">学员没有录音</div>

      <div v-if="result" class="speak-result">
        <div class="row" style="gap:10px;align-items:center;flex-wrap:wrap">
          <template v-if="result.recognized">
            <b class="speak-overall" :style="{ color: barColor }">{{ Number(result.overall || 0).toFixed(0) }}</b>
            <span class="muted small">/ 100</span>
          </template>
          <span class="speak-grade">{{ gradeText }}</span>
          <span v-if="!result.graded" class="badge-soft">待老师批改</span>
        </div>

        <div v-if="result.recognized" class="speak-bars">
          <div class="bar-row">
            <span class="muted small">准确度</span>
            <div class="bar"><i :style="{ width: (result.accuracy || 0) + '%', background: barColor }"></i></div>
            <span class="muted small num">{{ Number(result.accuracy || 0).toFixed(0) }}</span>
          </div>
          <div class="bar-row">
            <span class="muted small">完整度</span>
            <div class="bar"><i :style="{ width: (result.completeness || 0) + '%' }"></i></div>
            <span class="muted small num">{{ Number(result.completeness || 0).toFixed(0) }}</span>
          </div>
          <div class="bar-row">
            <span class="muted small">流畅度</span>
            <div class="bar"><i :style="{ width: (result.fluency || 0) + '%' }"></i></div>
            <span class="muted small num">{{ Number(result.fluency || 0).toFixed(0) }}</span>
          </div>
          <div class="bar-row">
            <span class="muted small">清晰度<span class="ref-tag">参考</span></span>
            <div class="bar"><i :style="{ width: (result.clarity || 0) + '%' }"></i></div>
            <span class="muted small num">{{ Number(result.clarity || 0).toFixed(0) }}</span>
          </div>
        </div>

        <div class="muted small speak-disclaimer">评分基于本地语音识别，清晰度为参考，并非音素级发音测评。</div>
        <div v-if="wordRows.length" class="speak-words">
          <span v-for="(w, wi) in wordRows" :key="wi" class="speak-word" :class="w.status">
            {{ w.target }}<em v-if="w.status === 'sub'">{{ w.heard }}</em>
          </span>
        </div>
        <div v-if="result.transcript" class="speak-heard">
          <span class="muted small">识别到的内容：</span>{{ result.transcript }}
        </div>
      </div>
      <div v-else class="muted small" style="margin-top:6px">这份提交没有口语评分记录</div>
    </template>
  </div>
</template>

<style scoped>
.speak-q { margin-top: 8px; }
.speak-target {
  font-size: 17px;
  line-height: 1.7;
  padding: 10px 12px;
  border-radius: 10px;
  background: var(--line-2, #f1f3f5);
  color: var(--text-1, #212529);
}
.speak-btn {
  margin-left: 8px;
  border: 1px solid var(--line, #dee2e6);
  background: #fff;
  border-radius: 999px;
  padding: 2px 10px;
  font-size: 12px;
  cursor: pointer;
  vertical-align: middle;
}
.speak-taken { margin-top: 8px; }
.speak-result { margin-top: 10px; }
.speak-overall { font-size: 26px; line-height: 1; }
.speak-grade { font-size: 13px; color: var(--text-2, #495057); }
.speak-bars { margin: 10px 0 4px; display: grid; gap: 4px; }
.bar-row { display: flex; align-items: center; gap: 8px; }
.bar-row > span:first-child { width: 92px; flex: none; }
.bar {
  flex: 1;
  height: 6px;
  border-radius: 999px;
  background: var(--line, #e9ecef);
  overflow: hidden;
}
.bar > i { display: block; height: 100%; background: #4dabf7; border-radius: 999px; }
.bar-row .num { width: 30px; text-align: right; }
.ref-tag {
  margin-left: 4px;
  font-size: 10px;
  color: var(--text-3, #868e96);
  border: 1px solid var(--line, #dee2e6);
  border-radius: 4px;
  padding: 0 3px;
}
.speak-words { margin-top: 8px; line-height: 2; }
.speak-word {
  display: inline-block;
  margin: 0 6px 4px 0;
  padding: 1px 6px;
  border-radius: 6px;
  font-size: 14px;
  background: #e6fcf5;
  color: #087f5b;
}
.speak-word.sub { background: #fff4e6; color: #b35309; }
.speak-word.miss { background: #fff0f0; color: #c92a2a; text-decoration: line-through; }
.speak-word em { display: block; font-size: 11px; font-style: normal; opacity: 0.8; }
.speak-heard { margin-top: 8px; font-size: 13px; color: var(--text-2, #495057); }
.speak-disclaimer { margin-top: 8px; font-size: 12px; }
.speak-scanning {
  margin-top: 8px;
  height: 4px;
  border-radius: 999px;
  background: var(--line, #e9ecef);
  overflow: hidden;
}
.speak-scanning > span {
  display: block;
  height: 100%;
  width: 40%;
  border-radius: 999px;
  background: #4dabf7;
  animation: speak-slide 1.1s linear infinite;
}
@keyframes speak-slide {
  0% { transform: translateX(-100%); }
  100% { transform: translateX(260%); }
}
</style>
