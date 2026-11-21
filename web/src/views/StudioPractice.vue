<script setup>
import { computed, onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { api } from '../api'
import { store } from '../store'
import {
  fmtDate, fmtDur, toLocalInput, monthNow, practiceKindIcon, practiceKindLabel, subjectLabel,
  PRACTICE_KINDS, PRACTICE_SUBJECTS, QUESTION_TYPES
} from '../format'
import { practiceFileUrl } from '../files'
import { hasEnglish, speak } from '../tts'
import { toastOk, toastErr, confirmDialog } from '../ui'
import Modal from '../components/Modal.vue'
import Icon from '../components/Icon.vue'
import FormulaText from '../components/FormulaText.vue'
import AttachmentList from '../components/AttachmentList.vue'
import AnnotationEditor from '../components/AnnotationEditor.vue'
import SpeakingQuestion from '../components/SpeakingQuestion.vue'
import VoiceFeedback from '../components/VoiceFeedback.vue'

const route = useRoute()
const courseId = computed(() => route.params.courseId)

const course = ref(null)
const loading = ref(true)
const err = ref('')
const practices = ref([])
const tab = ref('practices')
// 口语评分引擎状态：出题时提示录音上限，批改时决定评分明细怎么解读
const asr = ref(null)

async function loadAsrStatus() {
  try {
    asr.value = await api('/api/speaking/status')
  } catch {
    asr.value = null // 老版本服务没有这个接口，按「未开启自动评分」处理
  }
}

function fmtScore(n) {
  const v = Number(n || 0)
  return v % 1 === 0 ? String(v) : v.toFixed(1)
}

function letter(i) {
  return String.fromCharCode(65 + i)
}

async function load() {
  loading.value = true
  err.value = ''
  try {
    course.value = await api(`/api/courses/${courseId.value}`)
    if (!course.value.can_manage) {
      err.value = '你没有管理该课程的权限'
      loading.value = false
      return
    }
    await loadPractices()
    loadAsrStatus()
  } catch (e) {
    err.value = e.message
  }
  loading.value = false
}
onMounted(load)

async function loadPractices() {
  const list = await api(`/api/practices?course_id=${courseId.value}`)
  practices.value = Array.isArray(list) ? list : []
}

// ---------------- 新建 / 编辑 ----------------

function blankQuestion(type = 'choice') {
  return {
    type,
    stem: '',
    options: type === 'choice' ? ['', ''] : [],
    // 不再「自动帮老师选一个答案」：选择 / 判断的答案必须老师自己点选
    answer: '',
    score: 5,
    analysis: ''
  }
}

function blankForm() {
  return {
    title: '',
    kind: 'homework',
    subject: 'english',
    description: '',
    deadline: '',
    duration: 0,
    published: true,
    allow_photo: true,
    allow_voice: true,
    questions: [blankQuestion('choice')]
  }
}

const showEdit = ref(false)
const editing = ref(null)
const saving = ref(false)
const form = ref(blankForm())

function openCreate() {
  editing.value = null
  form.value = blankForm()
  showEdit.value = true
}

async function openEdit(p) {
  try {
    const detail = await api(`/api/practices/${p.id}`)
    const pr = detail.practice
    editing.value = pr
    form.value = {
      title: pr.title,
      kind: pr.kind,
      subject: pr.subject,
      description: pr.description || '',
      deadline: toLocalInput(pr.deadline),
      duration: pr.duration || 0,
      published: !!pr.published,
      allow_photo: pr.allow_photo !== false,
      allow_voice: pr.allow_voice !== false,
      questions: (detail.questions || []).map((q) => ({
        type: q.type,
        stem: q.stem,
        options: q.options && q.options.length ? [...q.options] : (q.type === 'choice' ? ['', ''] : []),
        answer: q.answer || '',
        score: q.score || 5,
        analysis: q.analysis || ''
      }))
    }
    if (!form.value.questions.length) form.value.questions.push(blankQuestion('choice'))
    showEdit.value = true
  } catch (e) {
    toastErr(e)
  }
}

function addQuestion(type) {
  form.value.questions.push(blankQuestion(type))
}

function removeQuestion(i) {
  if (form.value.questions.length <= 1) {
    toastErr('至少保留一道题')
    return
  }
  form.value.questions.splice(i, 1)
}

function moveQuestion(i, dir) {
  const j = i + dir
  const arr = form.value.questions
  if (j < 0 || j >= arr.length) return
  const tmp = arr[i]
  arr[i] = arr[j]
  arr[j] = tmp
}

function changeType(q, type) {
  q.type = type
  // 切换题型时不自动填答案，避免「没填却自动选中一个错误答案」
  if (type === 'choice') {
    if (!Array.isArray(q.options) || q.options.length < 2) q.options = ['', '']
    if (!/^[A-H]$/.test(String(q.answer || '').toUpperCase())) q.answer = ''
    else q.answer = String(q.answer).toUpperCase()
  } else if (type === 'judge') {
    q.options = []
    if (q.answer !== 'true' && q.answer !== 'false') q.answer = ''
  } else if (type === 'speak') {
    // 口语跟读没有标准答案：要读的英文句子写在题干里，评分时作为识别提示词
    q.options = []
    q.answer = ''
  } else {
    q.options = []
    if (q.answer === 'true' || q.answer === 'false') q.answer = ''
  }
}

function addOption(q) {
  if (q.options.length >= 8) return
  q.options.push('')
}

function removeOption(q, i) {
  if (q.options.length <= 2) {
    toastErr('选择题至少保留两个选项')
    return
  }
  q.options.splice(i, 1)
  // 删掉的正好是当前正确答案时清空，让老师重新点选，而不是悄悄换一个
  const idx = String(q.answer || '').toUpperCase().charCodeAt(0) - 65
  if (q.answer && !(idx >= 0 && idx < q.options.length)) q.answer = ''
}

async function save() {
  if (saving.value) return
  if (!form.value.title.trim()) {
    toastErr('请填写练习标题')
    return
  }
  // 前端先校验：选择题 / 判断题必须由老师明确设置正确答案
  for (let i = 0; i < form.value.questions.length; i++) {
    const q = form.value.questions[i]
    const no = i + 1
    if (!String(q.stem || '').trim()) {
      toastErr(`第 ${no} 题还没有填写题干`)
      return
    }
    if (q.type === 'choice' && !/^[A-H]$/.test(String(q.answer || '').toUpperCase())) {
      toastErr(`第 ${no} 题还没有设置正确答案，请点选项左侧字母选择`)
      return
    }
    if (q.type === 'judge' && q.answer !== 'true' && q.answer !== 'false') {
      toastErr(`第 ${no} 题还没有选择正确答案（对 / 错）`)
      return
    }
    if (q.type === 'fill' && !String(q.answer || '').trim()) {
      toastErr(`第 ${no} 题还没有填写参考答案`)
      return
    }
    // 口语题与后端 buildPracticeQuestions 同规则：必须含英文、不超过 500 字符
    if (q.type === 'speak') {
      const txt = String(q.stem || '').trim()
      if (!/[A-Za-z]/.test(txt)) {
        toastErr(`第 ${no} 题的跟读文本要包含英文句子`)
        return
      }
      if ([...txt].length > 500) {
        toastErr(`第 ${no} 题跟读文本最长 500 个字符，请拆成几道题`)
        return
      }
    }
  }
  const payload = {
    title: form.value.title,
    kind: form.value.kind,
    subject: form.value.subject,
    description: form.value.description,
    deadline: form.value.deadline || '',
    duration: Number(form.value.duration) || 0,
    published: !!form.value.published,
    allow_photo: form.value.allow_photo !== false,
    allow_voice: form.value.allow_voice !== false,
    questions: form.value.questions.map((q) => ({
      type: q.type,
      stem: q.stem,
      options: q.type === 'choice' ? q.options.filter((o) => String(o).trim()) : [],
      answer: q.answer,
      score: Number(q.score) || 1,
      analysis: q.analysis || ''
    }))
  }
  saving.value = true
  try {
    if (editing.value) {
      await api(`/api/practices/${editing.value.id}`, { method: 'PUT', json: payload })
    } else {
      await api(`/api/courses/${courseId.value}/practices`, { method: 'POST', json: payload })
    }
    showEdit.value = false
    await loadPractices()
    toastOk(editing.value ? '已保存' : '练习已创建')
  } catch (e) {
    toastErr(e)
  } finally {
    saving.value = false
  }
}

async function togglePublish(p) {
  try {
    await api(`/api/practices/${p.id}`, {
      method: 'PUT',
      json: {
        title: p.title, kind: p.kind, subject: p.subject, description: p.description,
        deadline: p.deadline, duration: p.duration, published: !p.published
      }
    })
    p.published = !p.published
    toastOk(p.published ? '已发布，学员可见' : '已撤下')
  } catch (e) {
    toastErr(e)
  }
}

async function removePractice(p) {
  const ok = await confirmDialog(`确定删除《${p.title}》吗？学员的提交记录会一起删除。`, { danger: true, okText: '删除' })
  if (!ok) return
  try {
    await api(`/api/practices/${p.id}`, { method: 'DELETE' })
    await loadPractices()
    toastOk('已删除')
  } catch (e) {
    toastErr(e)
  }
}

// ---------------- 内置题库 ----------------

const showBank = ref(false)
const bankLoading = ref(false)
const bankSets = ref([])

function hasFormula(s) {
  return typeof s === 'string' && s.includes('$')
}

async function loadBank() {
  bankLoading.value = true
  try {
    const res = await api('/api/question-bank')
    bankSets.value = res?.sets || []
  } catch (e) {
    toastErr(e)
  } finally {
    bankLoading.value = false
  }
}

function openBank() {
  showBank.value = true
  if (!bankSets.value.length) loadBank()
}

// importBankSet 把题库里的题追加进当前出题表单（空表单直接替换）
function importBankSet(set) {
  const list = (set?.questions || []).map((q) => ({
    type: q.type,
    stem: q.stem,
    options: q.options ? [...q.options] : [],
    answer: q.answer || (q.type === 'judge' ? 'true' : ''),
    score: q.score || 2,
    analysis: q.analysis || ''
  }))
  if (!list.length) return
  const hasContent = form.value.questions.some((q) => String(q.stem || '').trim())
  if (hasContent) {
    form.value.questions.push(...list)
  } else {
    form.value.questions = list
  }
  if (!form.value.title.trim()) form.value.title = set.name
  if (set.subject) form.value.subject = set.subject
  showBank.value = false
  toastOk(`已导入「${set.name}」${list.length} 道题`)
}

// ---------------- 试卷 OCR 解析 ----------------
const ocrOpen = ref(false)
const ocrFiles = ref([])
const ocrParsing = ref(false)
const ocrDraft = ref(null)
const ocrIncluded = computed(() => (ocrDraft.value || []).filter((q) => q.include).length)

function ocrPick(ev) {
  const files = [...(ev.target.files || [])]
  ev.target.value = ''
  if (!files.length) return
  const pdf = files.find((f) => /\.pdf$/i.test(f.name))
  const okMimes = ['image/png', 'image/jpeg', 'image/webp']
  ocrFiles.value = pdf ? [pdf] : files.filter((f) => okMimes.includes(f.type)).slice(0, 6)
  if (!ocrFiles.value.length) toastErr('仅支持 JPG / PNG / WebP 照片或 PDF')
}

async function ocrParse() {
  if (!ocrFiles.value.length || ocrParsing.value) return
  ocrParsing.value = true
  try {
    const fd = new FormData()
    const pdf = ocrFiles.value.find((f) => /\.pdf$/i.test(f.name))
    if (pdf) fd.append('pdf', pdf)
    else ocrFiles.value.forEach((f) => fd.append('images', f))
    const res = await api('/api/paper/parse', { method: 'POST', body: fd })
    ocrDraft.value = (res.questions || []).map((q) => ({
      ...q, include: true, subject: q.subject || '', analysis: q.analysis || '',
      options: q.type === 'choice' ? [...(q.options || []), '', '', '', ''].slice(0, 4) : []
    }))
  } catch (e) {
    toastErr(e)
  }
  ocrParsing.value = false
}

function ocrTypeChange(q) {
  if (q.type === 'choice') q.options = [...(q.options || []), '', '', '', ''].slice(0, 4)
}

// ocrImport 把勾选的草稿并入当前出题表单（空表单直接替换），老师检查后保存
function ocrImport() {
  const picked = (ocrDraft.value || []).filter((q) => q.include)
  const list = picked.map((q) => ({
    type: q.type, stem: q.stem,
    options: q.type === 'choice' ? q.options.filter((o) => o.trim()) : [],
    answer: q.answer, score: Number(q.score) || 2, analysis: q.analysis || ''
  }))
  if (!list.length) { toastErr('请至少勾选一道题'); return }
  const hasContent = form.value.questions.some((q) => String(q.stem || '').trim())
  if (hasContent) form.value.questions.push(...list)
  else form.value.questions = list
  const subs = new Set(picked.map((q) => q.subject).filter(Boolean))
  if (subs.size === 1) form.value.subject = [...subs][0]
  ocrOpen.value = false
  ocrDraft.value = null
  ocrFiles.value = []
  toastOk(`已并入 ${list.length} 道题，检查答案后保存`)
}

function ocrClose() {
  if (ocrParsing.value) return
  ocrOpen.value = false
  ocrDraft.value = null
  ocrFiles.value = []
}

// ---------------- 批改 ----------------

const showGrade = ref(false)
const gradePractice = ref(null)
const submissions = ref([])
const gradeQuestions = ref([])
const gradeLoading = ref(false)
const gradeTarget = ref(null)
const gradeForm = ref({ score: 0, comment: '' })
const gradeSaving = ref(false)
const gradeVoice = ref({ key: '', duration: 0 })

async function openGrade(p) {
  gradePractice.value = p
  showGrade.value = true
  gradeLoading.value = true
  gradeTarget.value = null
  submissions.value = []
  gradeQuestions.value = []
  try {
    const [subs, detail] = await Promise.all([
      api(`/api/practices/${p.id}/submissions`),
      api(`/api/practices/${p.id}`)
    ])
    submissions.value = Array.isArray(subs) ? subs : []
    gradeQuestions.value = detail.questions || []
    if (submissions.value.length) pickSubmission(submissions.value[0])
  } catch (e) {
    toastErr(e)
  } finally {
    gradeLoading.value = false
  }
}

function pickSubmission(s) {
  gradeTarget.value = s
  gradeForm.value = { score: Number(s.score || 0), comment: s.comment || '' }
  gradeAnnotations.value = JSON.parse(JSON.stringify(s.annotations || {}))
  gradeVoice.value = { key: '', duration: 0 }
}

function onVoiceSaved(r) {
  gradeVoice.value = { key: r?.key || '', duration: r?.duration || 0 }
}

function answerOf(s, qid) {
  const hit = (s.answers || []).find((a) => a.question_id === qid)
  return hit ? hit.answer : ''
}

// 口语题存的是录音 key，识别与打分明细在 answers[].speaking 里
function speakingOf(s, qid) {
  const hit = (s.answers || []).find((a) => a.question_id === qid)
  return hit?.speaking || null
}

// ---------------- 圈画批注 ----------------

const annotating = ref(null) // { att, shapes }
const gradeAnnotations = ref({})
const IPA_SYMBOLS = ['ə', 'æ', 'ɑː', 'ɒ', 'ɔː', 'ɪ', 'iː', 'ʊ', 'uː', 'ʌ', 'ɜː', 'e', 'θ', 'ð', 'ʃ', 'ʒ', 'tʃ', 'dʒ', 'ŋ', 'ˈ', 'ˌ']

function openAnnotate(att) {
  annotating.value = { att, shapes: (gradeAnnotations.value[att.key] || []).map((x) => ({ ...x })) }
}

function saveAnnotation(shapes) {
  if (!annotating.value) return
  const key = annotating.value.att.key
  const next = { ...gradeAnnotations.value }
  if (shapes && shapes.length) next[key] = shapes
  else delete next[key]
  gradeAnnotations.value = next
  if (gradeTarget.value) gradeTarget.value = { ...gradeTarget.value, annotations: { ...next } }
  annotating.value = null
  toastOk('批注已加好，记得点「保存批改」')
}

function addIpa(sym) {
  gradeForm.value.comment = (gradeForm.value.comment || '') + sym
}

async function saveGrade() {
  if (!gradeTarget.value || gradeSaving.value) return
  gradeSaving.value = true
  try {
    const updated = await api(`/api/practices/${gradePractice.value.id}/submissions/${gradeTarget.value.id}/grade`, {
      method: 'POST',
      json: {
        score: Number(gradeForm.value.score) || 0,
        comment: gradeForm.value.comment || '',
        annotations: gradeAnnotations.value,
        feedback_audio: gradeVoice.value.key || '',
        feedback_audio_duration: gradeVoice.value.duration || 0
      }
    })
    const i = submissions.value.findIndex((x) => x.id === updated.id)
    if (i >= 0) submissions.value[i] = updated
    gradeTarget.value = updated
    gradeAnnotations.value = JSON.parse(JSON.stringify(updated.annotations || {}))
    gradeVoice.value = { key: '', duration: 0 }
    toastOk('批改已保存')
  } catch (e) {
    toastErr(e)
  } finally {
    gradeSaving.value = false
  }
}

// ---------------- 打卡统计 ----------------

const statsMonth = ref(monthNow())
const stats = ref([])
const statsLoading = ref(false)

async function loadStats() {
  statsLoading.value = true
  try {
    const list = await api(`/api/courses/${courseId.value}/checkins?month=${statsMonth.value}`)
    stats.value = Array.isArray(list) ? list : []
  } catch (e) {
    toastErr(e)
  } finally {
    statsLoading.value = false
  }
}

function switchTab(name) {
  tab.value = name
  if (name === 'checkins') loadStats()
}
</script>

<template>
  <div class="container">
    <div class="row" style="margin-bottom:10px">
      <RouterLink :to="'/studio/' + courseId" class="btn ghost small"><Icon name="arrow-left" :size="16" /> 返回课程管理</RouterLink>
    </div>

    <div class="page-head">
      <div>
        <h1 class="page-title">作业与练习</h1>
        <div class="page-sub">{{ course?.title || '加载中…' }} · 出题、发布与批改</div>
      </div>
      <button class="btn primary" @click="openCreate"><Icon name="plus" :size="16" /> 新建练习</button>
    </div>

    <div v-if="loading" class="skeleton" style="height:220px"></div>
    <div v-else-if="err" class="alert error">{{ err }}</div>

    <template v-else>
      <div class="tabs">
        <button class="tab" :class="{ active: tab === 'practices' }" @click="switchTab('practices')">作业练习 {{ practices.length }}</button>
        <!-- 打卡功能暂时隐藏（与练习中心同步下线，词书接上后一并恢复）
        <button class="tab" :class="{ active: tab === 'checkins' }" @click="switchTab('checkins')">打卡统计</button>
        -->
      </div>

      <template v-if="tab === 'practices'">
        <div v-if="!practices.length" class="card" style="text-align:center;padding:44px 20px;color:var(--text-3)">
          <Icon name="file-plus" :size="44" />
          <p style="margin:10px 0 0">还没有练习，点右上角「新建练习」出题吧</p>
          <p class="small">支持作业、考卷、单词练习、句子练习；题型有选择 / 填空 / 判断 / 简答</p>
        </div>

        <div v-for="p in practices" :key="p.id" class="card practice-manage-row">
          <div class="row" style="justify-content:space-between;align-items:flex-start;gap:12px">
            <div style="min-width:0">
              <div class="row" style="gap:8px">
                <span class="practice-kind" :class="p.kind">
                  <Icon :name="practiceKindIcon(p.kind)" :size="13" /> {{ practiceKindLabel(p.kind) }}
                </span>
                <span class="badge-soft">{{ subjectLabel(p.subject) }}</span>
                <span v-if="!p.published" class="badge-soft bad">未发布</span>
                <span v-if="p.allow_photo" class="badge-soft"><Icon name="camera" :size="11" /> 拍照</span>
                <span v-if="p.allow_voice" class="badge-soft"><Icon name="mic" :size="11" /> 语音</span>
              </div>
              <h3 style="margin:8px 0 4px;font-size:16px">{{ p.title }}</h3>
              <div class="muted small row" style="gap:14px;flex-wrap:wrap">
                <span>{{ p.question_count }} 题 · {{ fmtScore(p.total_score) }} 分</span>
                <span>已交 {{ p.submitted_count || 0 }}<template v-if="p.student_count"> / {{ p.student_count }} 人</template></span>
                <span v-if="p.pending_count" style="color:var(--warn)">待批改 {{ p.pending_count }}</span>
                <span v-if="p.deadline">截止 {{ fmtDate(p.deadline) }}</span>
              </div>
            </div>
            <div class="row" style="gap:8px;flex-shrink:0;flex-wrap:wrap">
              <button class="btn small" @click="togglePublish(p)">{{ p.published ? '撤下' : '发布' }}</button>
              <button class="btn small" @click="openEdit(p)"><Icon name="edit" :size="14" /> 编辑</button>
              <button class="btn small" @click="openGrade(p)"><Icon name="check" :size="14" /> 批改</button>
              <button class="btn small danger" title="删除" @click="removePractice(p)"><Icon name="trash" :size="14" /></button>
            </div>
          </div>
        </div>
      </template>

      <!-- 打卡统计面板暂时隐藏（入口已下线，代码保留便于恢复）
      <template v-else>
        <div class="card">
          <div class="row" style="justify-content:space-between;margin-bottom:14px">
            <div class="row">
              <input v-model="statsMonth" type="month" class="input" style="width:170px" />
              <button class="btn small" @click="loadStats">查询</button>
            </div>
            <span class="muted small">按学员统计本月打卡天数与词句数量</span>
          </div>
          <div v-if="statsLoading" class="skeleton" style="height:120px"></div>
          <div v-else-if="!stats.length" class="empty" style="padding:26px 0">本月还没有学员打卡</div>
          <div v-else class="table-wrap">
            <table class="table">
              <thead>
                <tr><th>学员</th><th>打卡天数</th><th>词句数量</th><th>今日</th></tr>
              </thead>
              <tbody>
                <tr v-for="s in stats" :key="s.student_id">
                  <td>{{ s.student_name || '学员 #' + s.student_id }}</td>
                  <td>{{ s.days }} 天</td>
                  <td>{{ s.count }} 个</td>
                  <td><span v-if="s.today" class="badge-soft ok">已打卡</span><span v-else class="muted small">—</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </template>
      -->
    </template>

    <!-- 出题弹窗 -->
    <Modal v-if="showEdit" :title="editing ? '编辑练习' : '新建练习'" wide :close-on-mask="false" @close="!saving && (showEdit = false)">
      <div class="form-grid">
        <div class="field">
          <label>练习标题 *</label>
          <input v-model="form.title" class="input" placeholder="例如：Unit 1 单词小测" />
        </div>
        <div class="field">
          <label>类型</label>
          <select v-model="form.kind" class="select">
            <option v-for="k in PRACTICE_KINDS" :key="k.id" :value="k.id">{{ k.name }}</option>
          </select>
        </div>
        <div class="field">
          <label>科目</label>
          <select v-model="form.subject" class="select">
            <option v-for="s in PRACTICE_SUBJECTS" :key="s.id" :value="s.id">{{ s.name }}</option>
          </select>
        </div>
        <div class="field">
          <label>截止时间（选填）</label>
          <input v-model="form.deadline" type="datetime-local" class="input" />
        </div>
        <div class="field">
          <label>建议用时（分钟，0 = 不限）</label>
          <input v-model.number="form.duration" type="number" min="0" max="1440" class="input" />
        </div>
        <div class="field">
          <label>发布状态</label>
          <label class="switch" :class="{ on: form.published }" @click="form.published = !form.published">
            <span class="switch-track"><span class="switch-dot"></span></span>
            <span class="small">{{ form.published ? '已发布（学员可见）' : '暂不发布' }}</span>
          </label>
        </div>
        <div class="field">
          <label>作业提交方式</label>
          <div class="row" style="gap:16px;flex-wrap:wrap">
            <label class="switch" :class="{ on: form.allow_photo }" @click="form.allow_photo = !form.allow_photo">
              <span class="switch-track"><span class="switch-dot"></span></span>
              <span class="small">允许拍照提交</span>
            </label>
            <label class="switch" :class="{ on: form.allow_voice }" @click="form.allow_voice = !form.allow_voice">
              <span class="switch-track"><span class="switch-dot"></span></span>
              <span class="small">允许语音提交</span>
            </label>
          </div>
          <div class="muted small" style="margin-top:4px">勾选后学员可以只用照片 / 录音交作业（没有题目也能发布）</div>
        </div>
      </div>

      <div class="field">
        <label>说明（选填）</label>
        <textarea v-model="form.description" class="textarea" style="min-height:64px" placeholder="例如：Unit 1 单词表，交卷后自动判分"></textarea>
      </div>

      <div class="divider"></div>
      <div class="row" style="justify-content:space-between;margin-bottom:10px">
        <div class="panel-title" style="margin:0"><Icon name="edit" :size="17" /> 题目（{{ form.questions.length }}）</div>
        <div class="row" style="gap:6px">
          <button class="btn small" @click="openBank"><Icon name="book" :size="13" /> 从题库导入</button>
          <button class="btn small" :disabled="!store.config?.ai"
            :title="store.config?.ai ? '拍照 / PDF 识别试卷题目' : '需要管理员配置 AI_URL 后可用'"
            @click="ocrOpen = true"><Icon name="camera" :size="13" /> 试卷解析</button>
          <button v-for="t in QUESTION_TYPES" :key="t.id" class="btn small" @click="addQuestion(t.id)">
            <Icon name="plus" :size="13" /> {{ t.name }}
          </button>
        </div>
      </div>

      <div v-for="(q, qi) in form.questions" :key="qi" class="q-editor">
        <div class="row" style="justify-content:space-between;align-items:center">
          <div class="row" style="gap:8px">
            <b>第 {{ qi + 1 }} 题</b>
            <select :value="q.type" class="select" style="width:110px;height:32px" @change="changeType(q, $event.target.value)">
              <option v-for="t in QUESTION_TYPES" :key="t.id" :value="t.id">{{ t.name }}</option>
            </select>
            <span class="muted small">分值</span>
            <input v-model.number="q.score" type="number" min="0.5" max="100" step="0.5" class="input" style="width:82px;height:32px" />
          </div>
          <div class="row" style="gap:4px">
            <button class="btn small ghost" :disabled="qi === 0" @click="moveQuestion(qi, -1)">上移</button>
            <button class="btn small ghost" :disabled="qi === form.questions.length - 1" @click="moveQuestion(qi, 1)">下移</button>
            <button class="btn small danger" @click="removeQuestion(qi)">删除</button>
          </div>
        </div>
        <textarea v-model="q.stem" class="textarea" style="min-height:60px;margin-top:10px" placeholder="题干，例如：“苹果”的英文是？公式用 $...$ 包住，例如 $x^2-5x+6=0$"></textarea>
        <div class="row" style="justify-content:space-between;gap:8px;margin-top:2px">
          <span class="muted small">支持 LaTeX 公式：$...$ 行内、$$...$$ 独立一行</span>
          <span v-if="hasFormula(q.stem)" class="preview-formula"><FormulaText :text="q.stem" /></span>
        </div>

        <template v-if="q.type === 'choice'">
          <div class="muted small" style="margin:8px 0 6px">选项（点左侧字母设为正确答案）</div>
          <div v-for="(opt, oi) in q.options" :key="oi" class="row" style="margin-bottom:6px;flex-wrap:nowrap">
            <button class="opt-letter" :class="{ active: String(q.answer).toUpperCase() === letter(oi) }"
              style="border:none;cursor:pointer" @click="q.answer = letter(oi)">{{ letter(oi) }}</button>
            <input v-model="q.options[oi]" class="input" :placeholder="'选项 ' + letter(oi)" />
            <button class="btn small ghost" @click="removeOption(q, oi)"><Icon name="close" :size="14" /></button>
          </div>
          <button v-if="q.options.length < 8" class="btn small" @click="addOption(q)"><Icon name="plus" :size="13" /> 添加选项</button>
        </template>

        <template v-else-if="q.type === 'judge'">
          <div class="row" style="margin-top:8px">
            <span class="muted small">正确答案</span>
            <select v-model="q.answer" class="select" style="width:120px">
              <option value="">请选择（必须手动设置）</option>
              <option value="true">对</option>
              <option value="false">错</option>
            </select>
            <span v-if="!q.answer" class="muted small" style="color:var(--warn)">未设置答案，保存时会提示</span>
          </div>
        </template>

        <template v-else-if="q.type === 'fill'">
          <input v-model="q.answer" class="input" style="margin-top:8px"
            placeholder="参考答案，多个可接受答案用 | 分隔，例如 apple|apples" />
        </template>

        <template v-else-if="q.type === 'speak'">
          <div style="margin-top:8px;padding:10px 12px;border-radius:10px;background:var(--line-2)">
            <div class="row" style="gap:8px;flex-wrap:wrap;align-items:center">
              <span class="badge-soft"><Icon name="mic" :size="12" /> 学员跟读上面这句话并录音</span>
              <button v-if="hasEnglish(q.stem)" class="btn small ghost" type="button" @click="speak(q.stem)">
                <Icon name="volume" :size="13" /> 试听
              </button>
            </div>
            <div v-if="String(q.stem || '').trim()" class="muted small" style="margin-top:8px">
              跟读内容：{{ [...String(q.stem).trim()].length }} 字符
            </div>
            <p class="muted small" style="margin:8px 0 0">
              口语题不填标准答案：题干里的英文句子就是评分依据。
              录音最长 {{ asr?.max_seconds || 60 }} 秒，{{ asr?.enabled ? '服务端已开启自动评分，学员当场看分数和逐词反馈' : '服务端未开启自动评分，学员交卷后由你人工批改' }}。
            </p>
          </div>
        </template>

        <template v-else>
          <textarea v-model="q.answer" class="textarea" style="min-height:56px;margin-top:8px"
            placeholder="参考答案（选填，老师批改时参考）"></textarea>
        </template>

        <input v-model="q.analysis" class="input" style="margin-top:8px" placeholder="解析（选填，出分后学员可见）" />
      </div>

      <template #foot>
        <button class="btn" :disabled="saving" @click="showEdit = false">取消</button>
        <button class="btn primary" :disabled="saving" @click="save">{{ saving ? '保存中…' : '保存' }}</button>
      </template>
    </Modal>

    <!-- 批改弹窗 -->
    <Modal v-if="showGrade" :title="'批改 · ' + (gradePractice?.title || '')" wide @close="showGrade = false">
      <div v-if="gradeLoading" class="skeleton" style="height:240px"></div>
      <div v-else-if="!submissions.length" class="empty" style="padding:30px 0">还没有学员提交</div>
      <div v-else class="grade-layout">
        <div class="grade-list">
          <button v-for="s in submissions" :key="s.id" class="grade-item"
            :class="{ active: gradeTarget && gradeTarget.id === s.id }" @click="pickSubmission(s)">
            <div class="row" style="justify-content:space-between">
              <b>{{ s.student_name || '学员 #' + s.student_id }}</b>
              <span class="badge-soft" :class="s.graded ? 'ok' : 'bad'">{{ s.graded ? '已批改' : '待批改' }}</span>
            </div>
            <div class="muted small" style="margin-top:2px">
              {{ s.graded ? '得分 ' + fmtScore(s.score) + ' / ' + fmtScore(s.total) : '客观题 ' + fmtScore(s.score) + ' 分' }}
            </div>
          </button>
        </div>

        <div v-if="gradeTarget" class="grade-detail">
          <div class="row" style="justify-content:space-between;margin-bottom:10px">
            <b>{{ gradeTarget.student_name || '学员 #' + gradeTarget.student_id }}</b>
            <span class="muted small">{{ fmtDate(gradeTarget.submitted_at) }} 提交</span>
          </div>

          <!-- 学员拍照 / 语音 -->
          <div v-if="gradeTarget.attachments && gradeTarget.attachments.length" class="grade-attach">
            <div class="row" style="justify-content:space-between;margin-bottom:8px">
              <b class="small"><Icon name="camera" :size="15" /> 学员提交的照片 / 语音</b>
              <span class="muted small">点照片上的「批注」可以圈画、写字</span>
            </div>
            <AttachmentList :attachments="gradeTarget.attachments" :annotations="gradeAnnotations"
              editable @annotate="openAnnotate" />
          </div>

          <div v-for="(q, qi) in gradeQuestions" :key="q.id" class="q-review">
            <div class="q-stem" style="font-size:13.5px">
              {{ qi + 1 }}. <FormulaText :text="q.stem" /> <span class="muted small">（{{ q.score }} 分）</span>
            </div>
            <SpeakingQuestion v-if="q.type === 'speak'" :practice-id="gradePractice?.id || 0" :question="q"
              :model-value="answerOf(gradeTarget, q.id)" :speaking="speakingOf(gradeTarget, q.id)" :asr="asr"
              mode="review" />
            <div v-else class="small" style="margin-top:4px">
              <span class="muted">学员答案：</span>
              <b :style="{ color: answerOf(gradeTarget, q.id) ? 'inherit' : 'var(--text-3)' }">
                <FormulaText :text="answerOf(gradeTarget, q.id) || '未作答'" />
              </b>
              <template v-if="q.answer">
                <span class="muted" style="margin-left:14px">参考答案：</span>
                <b style="color:var(--brand-700)">
                  <FormulaText :text="q.type === 'judge' ? (q.answer === 'true' ? '对' : '错') : q.answer" />
                </b>
              </template>
            </div>
            <div v-if="q.analysis" class="muted small" style="margin-top:2px">解析：<FormulaText :text="q.analysis" /></div>
          </div>
          <div class="divider" style="margin:14px 0"></div>
          <div class="form-grid">
            <div class="field">
              <label>总分（满分 {{ fmtScore(gradePractice?.total_score) }}）</label>
              <input v-model.number="gradeForm.score" type="number" min="0" :max="gradePractice?.total_score || 100" step="0.5" class="input" />
            </div>
          </div>
          <div class="field">
            <label>评语（选填）· 可插入音标帮学员纠正读音</label>
            <textarea v-model="gradeForm.comment" class="textarea" rows="3"
              placeholder="例如：单词拼写再细心一点；apple 的读音是 ˈæpl，注意重音"></textarea>
            <div class="ipa-bar">
              <span class="muted small">常用音标：</span>
              <button v-for="s in IPA_SYMBOLS" :key="s" class="ipa-key" type="button" @click="addIpa(s)">{{ s }}</button>
            </div>
          </div>
          <!-- 语音评语：录音后保存批改，学员出分后可回放 -->
          <div class="field">
            <VoiceFeedback :practice-id="gradePractice?.id || 0" :submission-id="gradeTarget.id"
              :existing-url="gradeTarget.feedback_audio ? `/api/practices/${gradePractice?.id}/submissions/${gradeTarget.id}/feedback-audio` : ''"
              @saved="onVoiceSaved" />
          </div>
          <div class="row" style="justify-content:flex-end">
            <button class="btn primary" :disabled="gradeSaving" @click="saveGrade">{{ gradeSaving ? '保存中…' : '保存批改' }}</button>
          </div>
        </div>
      </div>
    </Modal>

    <!-- 圈画批注 -->
    <AnnotationEditor v-if="annotating" :src="practiceFileUrl(annotating.att.key)" :shapes="annotating.shapes"
      :title="'批注 · ' + (gradeTarget?.student_name || '学员')" @close="annotating = null" @save="saveAnnotation" />

    <!-- 内置题库 -->
    <Modal v-if="showBank" title="内置题库（导入到本练习）" wide @close="showBank = false">
      <div v-if="bankLoading" class="skeleton" style="height:220px"></div>
      <div v-else class="bank-grid">
        <div v-for="set in bankSets" :key="set.id" class="card bank-card">
          <div class="row" style="justify-content:space-between;gap:8px">
            <b>{{ set.name }}</b>
            <span class="badge-soft">{{ subjectLabel(set.subject) }}</span>
          </div>
          <p class="muted small" style="margin:6px 0">{{ set.desc }}</p>
          <div class="muted small">{{ set.questions.length }} 题 · {{ set.grade }} · {{ set.source }}</div>
          <div class="row" style="justify-content:flex-end;margin-top:10px">
            <button class="btn small primary" @click="importBankSet(set)">
              <Icon name="plus" :size="13" /> 导入 {{ set.questions.length }} 道题
            </button>
          </div>
        </div>
      </div>
    </Modal>

    <!-- 试卷 OCR 解析 -->
    <Modal v-if="ocrOpen" title="试卷解析（OCR）" xl @close="ocrClose">
      <template v-if="!ocrDraft">
        <p class="muted small" style="margin-top:0">
          上传试卷照片（JPG / PNG / WebP，最多 6 张）或带文本层的 PDF，AI 识别整理成题目草稿，
          审核编辑后并入本练习。扫描版 PDF 没有文本层，请改为拍照上传。
        </p>
        <label class="ocr-drop">
          <Icon name="camera" :size="26" />
          <span>点击选择照片 / PDF</span>
          <input type="file" accept="image/png,image/jpeg,image/webp,.pdf" multiple style="display:none" @change="ocrPick" />
        </label>
        <div v-if="ocrFiles.length" class="ocr-files">
          <span v-for="(f, i) in ocrFiles" :key="i" class="ocr-file">
            <Icon name="doc" :size="14" /> {{ f.name }}
            <button type="button" class="close-x" style="font-size:15px" @click="ocrFiles.splice(i, 1)">×</button>
          </span>
        </div>
        <div class="row" style="justify-content:flex-end;margin-top:14px">
          <button class="btn" :disabled="ocrParsing" @click="ocrClose">取消</button>
          <button class="btn primary" :disabled="!ocrFiles.length || ocrParsing" @click="ocrParse">
            {{ ocrParsing ? '识别中…（约 30-90 秒）' : '开始解析' }}
          </button>
        </div>
      </template>
      <template v-else>
        <div class="row" style="justify-content:space-between;margin-bottom:10px">
          <span class="muted small">共 {{ ocrDraft.length }} 题，可编辑修正后勾选并入练习</span>
          <button class="btn ghost small" @click="ocrDraft = null; ocrFiles = []">重新上传</button>
        </div>
        <div class="ocr-list">
          <div v-for="(q, qi) in ocrDraft" :key="qi" class="ocr-q" :class="{ off: !q.include }">
            <div class="row" style="gap:10px">
              <label class="row" style="gap:6px;cursor:pointer"><input v-model="q.include" type="checkbox" /> 并入</label>
              <select v-model="q.type" class="select small" style="width:100px" @change="ocrTypeChange(q)">
                <option v-for="t in QUESTION_TYPES" :key="t.id" :value="t.id">{{ t.name }}</option>
              </select>
              <select v-model="q.subject" class="select small" style="width:110px">
                <option value="">未指定科目</option>
                <option v-for="s in PRACTICE_SUBJECTS" :key="s.id" :value="s.id">{{ s.name }}</option>
              </select>
              <label class="row muted small" style="gap:4px">分值
                <input v-model.number="q.score" type="number" min="1" class="input small" style="width:64px" />
              </label>
            </div>
            <textarea v-model="q.stem" class="input" rows="2" style="margin-top:8px" placeholder="题干"></textarea>
            <div v-if="q.type === 'choice'" class="form-grid" style="margin-top:8px">
              <div v-for="(o, oi) in q.options" :key="oi" class="field" style="margin-bottom:8px">
                <label>选项 {{ 'ABCD'[oi] }}</label>
                <input v-model="q.options[oi]" class="input" />
              </div>
            </div>
            <div class="form-grid" style="margin-top:8px">
              <div class="field" style="margin-bottom:0">
                <label>答案{{ q.type === 'judge' ? '（true / false）' : '' }}</label>
                <input v-model="q.answer" class="input" />
              </div>
              <div class="field" style="margin-bottom:0">
                <label>解析</label>
                <input v-model="q.analysis" class="input" />
              </div>
            </div>
          </div>
        </div>
        <div class="row" style="justify-content:flex-end;margin-top:14px">
          <button class="btn" @click="ocrClose">取消</button>
          <button class="btn primary" :disabled="!ocrIncluded" @click="ocrImport">
            并入选中（{{ ocrIncluded }}）
          </button>
        </div>
      </template>
    </Modal>
  </div>
</template>
