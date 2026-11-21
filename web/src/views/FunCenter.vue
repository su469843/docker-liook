<script setup>
import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { api } from '../api'
import { store } from '../store'
import { toastErr } from '../ui'
import { PRACTICE_SUBJECTS, fmtRel } from '../format'
import Icon from '../components/Icon.vue'
import FormulaText from '../components/FormulaText.vue'

const me = ref(null)
const board = ref([])
const myRank = ref(0)
const boardScope = ref('all')
const loading = ref(true)
const quizSubject = ref('')

// ---------------- 游戏状态 ----------------
const game = ref(null) // {mode, phase:'play'|'result', session, ...}
const starting = ref(false)
let timer = null
let advancing = false

function stopTimer() {
  if (timer) { clearInterval(timer); timer = null }
}

async function loadAll() {
  try {
    const [m, b] = await Promise.all([
      api('/api/gamify/me'),
      api('/api/gamify/leaderboard?scope=' + boardScope.value)
    ])
    me.value = m
    board.value = b.rows || []
    myRank.value = b.my_rank || 0
  } catch (e) {
    toastErr(e)
  }
  loading.value = false
}

async function switchScope(s) {
  boardScope.value = s
  try {
    const b = await api('/api/gamify/leaderboard?scope=' + s)
    board.value = b.rows || []
    myRank.value = b.my_rank || 0
  } catch (e) {
    toastErr(e)
  }
}

onMounted(loadAll)
watch(() => store.gamifyTick, () => { if (!game.value) loadAll() })
onBeforeUnmount(stopTimer)

function shuffle(arr) {
  const a = [...arr]
  for (let i = a.length - 1; i > 0; i--) {
    const j = Math.floor(Math.random() * (i + 1))
    ;[a[i], a[j]] = [a[j], a[i]]
  }
  return a
}

// ---------------- 知识闯关 ----------------
async function startQuiz() {
  if (starting.value) return
  starting.value = true
  try {
    const body = { mode: 'quiz' }
    if (quizSubject.value) body.subject = quizSubject.value
    const res = await api('/api/gamify/game/start', { method: 'POST', json: body })
    game.value = {
      mode: 'quiz', phase: 'play', session: res.session,
      questions: res.questions, idx: 0, answers: res.questions.map(() => ''),
      left: res.time_limit, perQ: res.time_limit, result: null
    }
    stopTimer()
    timer = setInterval(() => {
      const g = game.value
      if (!g || g.phase !== 'play') return
      g.left--
      if (g.left <= 0) quizNext()
    }, 1000)
  } catch (e) {
    toastErr(e)
  }
  starting.value = false
}

function quizPick(letter) {
  const g = game.value
  if (!g || g.phase !== 'play' || advancing) return
  g.answers[g.idx] = letter
  advancing = true
  setTimeout(() => { advancing = false; quizNext() }, 260)
}

function quizNext() {
  const g = game.value
  // advancing 期间由作答的 setTimeout 负责推进，定时器滴答不抢跑（否则跳题）
  if (!g || g.phase !== 'play' || advancing) return
  if (g.idx >= g.questions.length - 1) { finishQuiz(); return }
  g.idx++
  g.left = g.perQ
}

async function finishQuiz() {
  const g = game.value
  if (!g || g.phase !== 'play') return
  stopTimer()
  g.phase = 'submitting'
  try {
    const res = await api('/api/gamify/game/finish', {
      method: 'POST',
      json: {
        session: g.session,
        answers: g.questions.map((q, i) => ({ idx: i, answer: g.answers[i] || '' }))
      }
    })
    g.result = res
    g.phase = 'result'
    loadAll()
  } catch (e) {
    toastErr(e)
    game.value = null
  }
}

// ---------------- 单词消消乐 ----------------
async function startWords() {
  if (starting.value) return
  starting.value = true
  try {
    const res = await api('/api/gamify/game/start', { method: 'POST', json: { mode: 'words' } })
    const tiles = shuffle(res.pairs.flatMap((p) => [
      { key: 'w' + p.id, kind: 'word', id: p.id, text: p.word, gone: false },
      { key: 'm' + p.id, kind: 'meaning', id: p.id, text: p.meaning, gone: false }
    ]))
    game.value = {
      mode: 'words', phase: 'play', session: res.session,
      tiles, picked: null, badKeys: [], found: 0, pairCount: res.pairs.length,
      matches: [], left: res.time_limit, total: res.time_limit, result: null
    }
    stopTimer()
    timer = setInterval(() => {
      const g = game.value
      if (!g || g.phase !== 'play') return
      g.left--
      if (g.left <= 0) finishWords()
    }, 1000)
  } catch (e) {
    toastErr(e)
  }
  starting.value = false
}

function tileClick(t) {
  const g = game.value
  if (!g || g.phase !== 'play' || t.gone) return
  if (g.picked === t.key) { g.picked = null; return }
  if (!g.picked) { g.picked = t.key; return }
  const a = g.tiles.find((x) => x.key === g.picked)
  g.picked = null
  if (a && a.kind !== t.kind && a.id === t.id) {
    a.gone = true
    t.gone = true
    g.found++
    g.matches.push({ id: t.id, meaning: t.kind === 'meaning' ? t.text : a.text })
    if (g.found >= g.pairCount) finishWords()
  } else {
    g.badKeys = [a ? a.key : '', t.key]
    setTimeout(() => { if (game.value === g) g.badKeys = [] }, 420)
  }
}

async function finishWords() {
  const g = game.value
  if (!g || g.phase !== 'play') return
  stopTimer()
  g.phase = 'submitting'
  try {
    const res = await api('/api/gamify/game/finish', {
      method: 'POST',
      json: { session: g.session, matches: g.matches }
    })
    g.result = res
    g.phase = 'result'
    loadAll()
  } catch (e) {
    toastErr(e)
    game.value = null
  }
}

function quitGame() {
  stopTimer()
  game.value = null
  loadAll()
}

function playAgain() {
  const mode = game.value?.mode
  game.value = null
  if (mode === 'quiz') startQuiz()
  else if (mode === 'words') startWords()
}

function optionLetters(n) {
  return 'ABCDEFGH'.slice(0, n).split('')
}
function judgeOptions() {
  return [{ v: 'true', label: '对' }, { v: 'false', label: '错' }]
}
function isRight(reviewItem, letter, optText) {
  const ra = String(reviewItem.right_answer || '').trim()
  if (ra.toUpperCase() === letter) return true
  // 兼容答案存选项原文的题（判分兼容内容型答案，回顾高亮同样兼容）
  return !!optText && ra !== '' && ra.replace(/\s+/g, '') === String(optText).replace(/\s+/g, '')
}
function isPicked(reviewItem, letter) {
  return String(reviewItem.answer || '').toUpperCase() === letter
}
</script>

<template>
  <div class="container">
    <!-- 游戏进行中 / 结算 -->
    <template v-if="game">
      <div class="page-head">
        <div>
          <h1 class="page-title">{{ game.mode === 'quiz' ? '知识闯关' : '单词消消乐' }}</h1>
          <div class="page-sub">{{ game.mode === 'quiz' ? '每题限时，答对一题得 10 分' : '点击单词和它的释义，配对消除' }}</div>
        </div>
        <button v-if="game.phase === 'play'" class="btn ghost small" @click="quitGame">退出本局</button>
      </div>

      <!-- 闯关答题 -->
      <div v-if="game.mode === 'quiz' && game.phase === 'play'" class="card quiz-arena">
        <div class="quiz-top">
          <span class="muted small">第 {{ game.idx + 1 }} / {{ game.questions.length }} 题</span>
          <span class="quiz-clock" :class="{ urgent: game.left <= 5 }"><Icon name="clock" :size="15" /> {{ game.left }}s</span>
        </div>
        <div class="timer-bar"><div class="timer-fill" :style="{ width: (game.left / game.perQ * 100) + '%' }"></div></div>
        <div class="quiz-stem">
          <FormulaText :text="game.questions[game.idx].stem" />
        </div>
        <div v-if="game.questions[game.idx].type === 'choice'" class="quiz-options">
          <button v-for="(opt, i) in game.questions[game.idx].options" :key="i"
            class="quiz-opt" :class="{ picked: game.answers[game.idx] === optionLetters(game.questions[game.idx].options.length)[i] }"
            @click="quizPick(optionLetters(game.questions[game.idx].options.length)[i])">
            <span class="opt-letter">{{ optionLetters(game.questions[game.idx].options.length)[i] }}</span>
            <FormulaText :text="opt" />
          </button>
        </div>
        <div v-else class="quiz-options two">
          <button v-for="o in judgeOptions()" :key="o.v" class="quiz-opt"
            :class="{ picked: game.answers[game.idx] === o.v }" @click="quizPick(o.v)">
            <span class="opt-letter">{{ o.label }}</span>
          </button>
        </div>
      </div>

      <!-- 消消乐棋盘 -->
      <div v-if="game.mode === 'words' && game.phase === 'play'" class="card quiz-arena">
        <div class="quiz-top">
          <span class="muted small">已配对 {{ game.found }} / {{ game.pairCount }}</span>
          <span class="quiz-clock" :class="{ urgent: game.left <= 15 }"><Icon name="clock" :size="15" /> {{ game.left }}s</span>
        </div>
        <div class="timer-bar"><div class="timer-fill" :style="{ width: (game.left / game.total * 100) + '%' }"></div></div>
        <div class="tile-grid">
          <button v-for="t in game.tiles" :key="t.key" class="tile"
            :class="[t.kind, { picked: game.picked === t.key, gone: t.gone, bad: game.badKeys.includes(t.key) }]"
            :disabled="t.gone" @click="tileClick(t)">
            <span class="tile-tag">{{ t.kind === 'word' ? '词' : '义' }}</span>
            <span class="tile-text">{{ t.text }}</span>
          </button>
        </div>
      </div>

      <div v-if="game.phase === 'submitting'" class="card" style="text-align:center;padding:40px">
        <div class="muted">判分中…</div>
      </div>

      <!-- 结算 -->
      <div v-if="game.phase === 'result' && game.result" class="card result-card">
        <div class="result-hero">
          <div class="result-score">{{ game.result.score }}<span class="muted small"> 分</span></div>
          <div class="result-meta">
            答对 {{ game.result.correct }} / {{ game.result.total }}
            <span v-if="game.result.points > 0" class="points-chip">+{{ game.result.points }} 积分</span>
            <span v-else-if="game.result.game_points_left <= 0" class="muted small">（今日游戏积分已达上限 60）</span>
            <span v-else class="muted small">（得分不足 5 分，未获积分）</span>
          </div>
          <div v-if="game.result.new_badges?.length" class="row" style="justify-content:center;gap:8px;margin-top:8px">
            <span v-for="b in game.result.new_badges" :key="b.code" class="badge-chip"><Icon :name="b.icon" :size="14" /> 新奖章 · {{ b.name }}</span>
          </div>
        </div>
        <div class="row" style="justify-content:center;gap:10px;margin:14px 0">
          <button class="btn primary" @click="playAgain"><Icon name="refresh" :size="15" /> 再来一局</button>
          <button class="btn" @click="quitGame">返回乐园</button>
        </div>
        <div class="review-list">
          <template v-if="game.mode === 'quiz'">
            <div v-for="r in game.result.review" :key="r.idx" class="review-item" :class="{ ok: r.correct }">
              <div class="row" style="gap:8px;align-items:flex-start">
                <Icon :name="r.correct ? 'check' : 'close'" :size="16" class="review-ico" />
                <div style="flex:1;min-width:0">
                  <FormulaText :text="r.stem" />
                  <div v-if="r.type === 'choice'" class="review-opts">
                    <span v-for="(opt, i) in r.options" :key="i" class="review-opt"
                      :class="{ right: isRight(r, optionLetters(r.options.length)[i], opt), wrong: isPicked(r, optionLetters(r.options.length)[i]) && !isRight(r, optionLetters(r.options.length)[i], opt) }">
                      {{ optionLetters(r.options.length)[i] }}. <FormulaText :text="opt" />
                    </span>
                  </div>
                  <div v-else class="muted small">你的答案：{{ r.answer === 'true' ? '对' : r.answer === 'false' ? '错' : (r.answer || '未作答') }} · 正确答案：{{ r.right_answer === 'true' ? '对' : '错' }}</div>
                  <div v-if="r.analysis" class="muted small" style="margin-top:4px"><FormulaText :text="r.analysis" /></div>
                </div>
              </div>
            </div>
          </template>
          <template v-else>
            <div v-for="r in game.result.review" :key="r.id" class="review-item" :class="{ ok: r.correct }">
              <Icon :name="r.correct ? 'check' : 'close'" :size="16" class="review-ico" />
              <span><b>{{ r.word }}</b> = {{ r.meaning }}</span>
            </div>
          </template>
        </div>
      </div>
    </template>

    <!-- 乐园主页 -->
    <template v-else>
      <div class="page-head">
        <div>
          <h1 class="page-title">学习乐园</h1>
          <div class="page-sub">学习赚积分、收集奖章，和同学比一比</div>
        </div>
      </div>

      <div v-if="loading" class="skeleton" style="height:260px"></div>
      <div v-else-if="me" class="fun-grid">
        <div class="fun-main">
          <div class="card points-hero">
            <div class="points-big">
              <span class="points-num">{{ me.points }}</span>
              <span class="points-unit">积分</span>
              <span class="title-chip"><Icon name="medal" :size="14" /> {{ me.title }}</span>
            </div>
            <div class="points-stats">
              <span><Icon name="fire" :size="15" /> 连续学习 <b>{{ me.streak }}</b> 天</span>
              <span><Icon name="spark" :size="15" /> 今日 <b>+{{ me.today_points }}</b></span>
              <span v-if="me.rank"><Icon name="trophy" :size="15" /> 排名 <b>#{{ me.rank }}</b></span>
              <span><Icon name="game" :size="15" /> 已玩 <b>{{ me.games_played }}</b> 局</span>
            </div>
            <div class="muted small">完课 +5 · 交练习 +10 · 满分再 +10 · 学会新词 +2 · 打卡 +3 · 每日登录 +2</div>
          </div>

          <div class="game-row">
            <div class="card game-card">
              <span class="game-ico quiz"><Icon name="target" :size="26" /></span>
              <h3>知识闯关</h3>
              <p class="muted small">10 道选择 / 判断题，每题 15 秒。题目来自内置题库（英语词汇 / 数学公式 / 语文古诗文），答对越多积分越多。</p>
              <div class="row" style="gap:8px;margin-top:auto">
                <select v-model="quizSubject" class="select small" style="flex:1">
                  <option value="">全部科目</option>
                  <option v-for="s in PRACTICE_SUBJECTS.filter((x) => (me.quiz_subjects || []).includes(x.id))" :key="s.id" :value="s.id">{{ s.name }}</option>
                </select>
                <button class="btn primary small" :disabled="starting" @click="startQuiz">开始闯关</button>
              </div>
            </div>
            <div class="card game-card">
              <span class="game-ico words"><Icon name="game" :size="26" /></span>
              <h3>单词消消乐</h3>
              <p class="muted small">90 秒内把单词和释义配对消除。从内置词书随机抽词，全对且手速快有额外奖励。</p>
              <div class="row" style="margin-top:auto">
                <button class="btn primary small" :disabled="starting" @click="startWords">开始配对</button>
              </div>
            </div>
          </div>
          <div class="muted small" style="margin:-4px 0 12px 4px">小游戏积分每日上限 60，防刷也防沉迷</div>

          <div class="card">
            <div class="card-head">
              <h3><Icon name="medal" :size="18" /> 奖章墙</h3>
              <span class="muted small">{{ me.badges.length }} / {{ me.badges.length + me.locked.length }} 已收集</span>
            </div>
            <div class="badge-wall">
              <div v-for="b in me.badges" :key="b.code" class="badge-item earned" :title="b.desc + '（' + fmtRel(b.earned_at) + '获得）'">
                <span class="badge-ico"><Icon :name="b.icon" :size="22" /></span>
                <span class="badge-name">{{ b.name }}</span>
                <span class="badge-desc">{{ b.desc }}</span>
              </div>
              <div v-for="b in me.locked" :key="b.code" class="badge-item locked" :title="b.desc">
                <span class="badge-ico"><Icon :name="b.icon" :size="22" /></span>
                <span class="badge-name">{{ b.name }}</span>
                <span class="badge-desc">{{ b.desc }}</span>
              </div>
            </div>
          </div>
        </div>

        <div class="fun-side">
          <div class="card">
            <div class="card-head">
              <h3><Icon name="trophy" :size="18" /> 积分榜</h3>
              <div class="seg">
                <button :class="{ active: boardScope === 'all' }" @click="switchScope('all')">总榜</button>
                <button :class="{ active: boardScope === 'week' }" @click="switchScope('week')">本周</button>
              </div>
            </div>
            <div v-if="!board.length" class="empty small"><span class="empty-ico"><Icon name="trophy" :size="34" /></span>还没有同学上榜，快去赚积分吧</div>
            <div v-else>
              <div v-for="(row, i) in board" :key="row.user_id" class="board-row" :class="{ me: row.user_id === store.user?.id }">
                <span class="board-rank" :class="'r' + (i + 1)">{{ i + 1 }}</span>
                <span class="board-name">{{ row.name }}<span v-if="row.user_id === store.user?.id" class="muted small">（我）</span></span>
                <span class="muted small"><Icon name="medal" :size="13" /> {{ row.badges }}</span>
                <b class="board-points">{{ row.points }}</b>
              </div>
            </div>
          </div>

          <div class="card">
            <div class="card-head"><h3><Icon name="chart" :size="18" /> 积分记录</h3></div>
            <div v-if="!me.recent.length" class="muted small">还没有积分记录</div>
            <div v-for="(log, i) in me.recent" :key="i" class="log-row">
              <span class="log-delta">+{{ log.delta }}</span>
              <span class="log-label">{{ log.label }}<span v-if="log.note" class="muted small"> · {{ log.note }}</span></span>
              <span class="muted small">{{ fmtRel(log.created_at) }}</span>
            </div>
          </div>
        </div>
      </div>
    </template>
  </div>
</template>
