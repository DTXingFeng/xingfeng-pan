<template>
  <main class="library">
    <header class="library-header">
      <div class="library-bar">
        <router-link class="back-link" to="/files"><el-icon><ArrowLeft /></el-icon> 文件</router-link>
        <span class="header-separator" />
        <h1>视频库</h1>
        <div class="index-control">
          <router-link class="similar-link" to="/videos/similar">相似视频</router-link>
          <span v-if="index.running" class="index-status" role="status">
            正在读取时长 {{ index.done }}{{ index.total ? ' / ' + index.total : '' }}
          </span>
          <el-button v-if="index.running" size="small" :loading="indexBusy" @click="changeIndex('delete')">停止</el-button>
          <el-button v-else size="small" :icon="Timer" :loading="indexBusy" @click="changeIndex('post')">补齐时长</el-button>
        </div>
      </div>
    </header>

    <div class="library-layout">
      <aside class="shelf" aria-label="视频分类">
        <button class="shelf-item" :class="{ active: !labelId }" @click="labelId = null">
          <el-icon><VideoCamera /></el-icon> 全部视频
        </button>
        <section v-for="kind in ['collection', 'tag']" :key="kind" class="shelf-section">
          <div class="shelf-heading">
            <h2>{{ kindName(kind) }}</h2>
            <el-button link :icon="Plus" :aria-label="'新建' + kindName(kind)" @click="openLabelEditor(kind)" />
          </div>
          <button
            v-for="label in labelsOf(kind)" :key="label.id" class="shelf-item"
            :class="{ active: label.id === labelId }" :title="label.name" @click="labelId = label.id"
          >
            <el-icon><component :is="kind === 'collection' ? Folder : PriceTag" /></el-icon>
            <span>{{ label.name }}</span>
          </button>
        </section>
      </aside>

      <section class="library-content">
        <div class="section-heading">
          <div>
            <h2>{{ currentLabel?.name || '全部视频' }}</h2>
            <p v-if="!loadError">{{ total }} 个视频</p>
          </div>
          <el-button :icon="Setting" @click="catalogOpen = true">管理标签和收藏夹</el-button>
        </div>

        <div class="library-filters">
          <el-input v-model="keyword" aria-label="搜索视频文件名" placeholder="搜索视频文件名" :prefix-icon="Search" clearable />
          <el-select v-model="labelId" class="mobile-label" clearable placeholder="全部分类" aria-label="筛选标签和收藏夹">
            <el-option-group v-for="kind in ['collection', 'tag']" :key="kind" :label="kindName(kind)">
              <el-option v-for="label in labelsOf(kind)" :key="label.id" :label="label.name" :value="label.id" />
            </el-option-group>
          </el-select>
          <el-select v-model="duration" aria-label="按时长筛选">
            <el-option v-for="[value, text] in durationOptions" :key="value" :value="value" :label="text" />
          </el-select>
          <el-select v-model="size" aria-label="按大小筛选">
            <el-option v-for="[value, text] in sizeOptions" :key="value" :value="value" :label="text" />
          </el-select>
          <el-select v-model="modified" aria-label="按修改时间筛选">
            <el-option v-for="[value, text] in modifiedOptions" :key="value" :value="value" :label="text" />
          </el-select>
          <el-select v-model="order" aria-label="视频排序">
            <el-option v-for="[value, text] in orderOptions" :key="value" :value="value" :label="text" />
          </el-select>
        </div>

        <p v-if="indexMessage" class="index-note" role="status">{{ indexMessage }}</p>
        <div v-if="videos.length" class="selection-bar">
          <el-checkbox :model-value="allSelected" :indeterminate="selected.length > 0 && !allSelected" @change="selectPage">全选本页</el-checkbox>
          <span v-if="selected.length">已选 {{ selected.length }} 个</span>
          <el-button plain :icon="PriceTag" size="small" :disabled="!selected.length" @click="openBatch">批量整理</el-button>
        </div>

        <el-alert v-if="loadError" :title="loadError" type="error" :closable="false" show-icon />
        <div v-else class="result-area" v-loading="loading">
          <div v-if="videos.length" class="video-grid">
            <article v-for="video in videos" :key="video.uuid" class="video-card" :class="{ selected: selected.includes(video.uuid) }">
              <button type="button" class="poster" :aria-label="'播放 ' + video.name" @click="play(video)">
                <img v-if="video.has_thumbnail" :src="'/api/thumb?uuid=' + video.uuid" alt="" loading="lazy" @error="video.has_thumbnail = false" />
                <el-icon v-else class="poster-placeholder"><Film /></el-icon>
                <span class="poster-play"><el-icon><VideoPlay /></el-icon></span>
                <span v-if="video.duration_ms != null" class="duration">{{ formatTime(video.duration_ms) }}</span>
              </button>
              <div class="card-body">
                <h3 :title="video.name">{{ video.name }}</h3>
                <button class="video-path" :title="parentPath(video.path) || '根目录'" @click="openDir(video)">
                  <el-icon><Folder /></el-icon><span>{{ parentPath(video.path) || '根目录' }}</span>
                </button>
                <div class="file-meta">
                  <span>{{ formatSize(video.size) }}</span>
                  <span v-if="video.width && video.height">{{ video.width }}×{{ video.height }}</span>
                  <span v-if="video.modified_ms" :title="'修改时间 ' + formatDate(video.modified_ms)">{{ formatDate(video.modified_ms) }}</span>
                </div>
                <div v-if="video.labels.length" class="card-labels">
                  <button v-for="label in video.labels" :key="label.id" :class="label.kind" @click="labelId = label.id">{{ label.name }}</button>
                </div>
                <div class="card-actions">
                  <el-checkbox :model-value="selected.includes(video.uuid)" :aria-label="'选择 ' + video.name" @change="value => selectVideo(video.uuid, value)" />
                  <el-button link :icon="Grid" @click="showPreview(video)">多帧速览</el-button>
                </div>
              </div>
            </article>
          </div>
          <el-empty v-else-if="!loading" description="没有符合条件的视频" :image-size="82" />
        </div>

        <el-pagination
          v-if="total > pageSize" v-model:current-page="page" :page-size="pageSize" :total="total"
          :pager-count="5" layout="prev, pager, next" class="library-pagination"
        />
      </section>
    </div>

    <el-dialog v-model="catalogOpen" title="标签和收藏夹" width="min(520px, 92vw)">
      <div class="catalog-add">
        <el-button :icon="Plus" @click="openLabelEditor('tag')">新建标签</el-button>
        <el-button :icon="Plus" @click="openLabelEditor('collection')">新建收藏夹</el-button>
      </div>
      <div v-for="label in labels" :key="label.id" class="catalog-row">
        <div><span class="label-type">{{ kindName(label.kind) }}</span> {{ label.name }}</div>
        <div class="catalog-actions">
          <el-button link type="primary" :aria-label="'改名 ' + label.name" @click="openLabelEditor(label.kind, label)">改名</el-button>
          <el-button link type="danger" :aria-label="'删除 ' + label.name" @click="deleteLabel(label)">删除</el-button>
        </div>
      </div>
    </el-dialog>

    <el-dialog v-model="editor.open" :title="(editor.id ? '修改' : '新建') + kindName(editor.kind)" width="min(400px, 92vw)">
      <el-input v-model="editor.name" maxlength="48" :aria-label="kindName(editor.kind) + '名称'" placeholder="输入名称" @keyup.enter="saveLabel" />
      <template #footer>
        <el-button @click="editor.open = false">取消</el-button>
        <el-button type="primary" :loading="editor.busy" :disabled="!editor.name.trim()" @click="saveLabel">保存</el-button>
      </template>
    </el-dialog>

    <el-dialog v-model="batch.open" title="批量整理" width="min(460px, 92vw)">
      <p class="batch-summary">对 {{ selected.length }} 个已选视频应用标签或收藏夹</p>
      <el-select v-model="batch.label" placeholder="选择标签或收藏夹" aria-label="选择标签或收藏夹" class="batch-select">
        <el-option-group v-for="kind in ['collection', 'tag']" :key="kind" :label="kindName(kind)">
          <el-option v-for="label in labelsOf(kind)" :key="label.id" :label="label.name" :value="label.id" />
        </el-option-group>
      </el-select>
      <el-button v-if="!labels.length" link type="primary" :icon="Plus" @click="openLabelEditor('tag')">新建标签</el-button>
      <template #footer>
        <el-button :disabled="!batch.label || batch.busy" @click="saveBatch(true)">移除关联</el-button>
        <el-button :disabled="!batch.label" :loading="batch.busy" type="primary" @click="saveBatch(false)">添加关联</el-button>
      </template>
    </el-dialog>

    <el-dialog v-model="preview.open" :title="preview.video?.name || '多帧速览'" width="min(760px, 94vw)" @close="closePreview">
      <div v-if="preview.loading" v-loading="true" class="preview-loading" role="status">{{ preview.progressText || '正在从原视频抽帧…' }}</div>
      <div v-else-if="preview.error" class="preview-error">
        <el-alert :title="preview.error" type="warning" :closable="false" show-icon />
        <el-button plain @click="showPreview(preview.video)">重试</el-button>
      </div>
      <div v-else-if="preview.sheet" class="contact-sheet" :class="{ portrait: preview.sheet.portrait }">
        <img :src="preview.sheet.url" :alt="preview.video.name + '的多帧速览'" @error="preview.error = '速览已失效，请重试'" />
        <ol class="contact-times" aria-label="抽帧时间点">
          <li v-for="(time, i) in preview.sheet.times_ms" :key="i">
            <span>{{ time < 0 ? '未取到画面' : formatTime(time) }}</span>
          </li>
        </ol>
      </div>
      <template #footer>
        <el-button v-if="preview.video && preview.onComputer && (preview.loading || preview.error)" @click="showPreview(preview.video, true)">用服务器生成</el-button>
        <el-button v-if="preview.video" :icon="VideoPlay" type="primary" @click="play(preview.video)">播放视频</el-button>
      </template>
    </el-dialog>
  </main>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ArrowLeft, Film, Folder, Grid, Plus, PriceTag, Search, Setting, Timer, VideoCamera, VideoPlay } from '@element-plus/icons-vue'
import http from '../utils/request.js'

const router = useRouter()
const api = '/api/video-library'
const videos = ref([])
const labels = ref([])
const total = ref(0)
const page = ref(1)
const pageSize = ref(24)
const keyword = ref('')
const duration = ref('all')
const size = ref('all')
const modified = ref('all')
const order = ref('recent')
const labelId = ref(null)
const selected = ref([])
const loading = ref(false)
const loadError = ref('')
const catalogOpen = ref(false)
const editor = reactive({ open: false, id: null, kind: 'tag', name: '', busy: false })
const batch = reactive({ open: false, label: null, busy: false })
const preview = reactive({ open: false, loading: false, video: null, sheet: null, error: '', onComputer: false, progressText: '' })
const index = ref({})
const indexBusy = ref(false)
let indexTimer
let listTimer
let listRequest
let previewRequest
let disposed = false

const durationOptions = [['all', '全部时长'], ['short', '不足 5 分钟'], ['medium', '5–30 分钟'], ['long', '30 分钟以上']]
const sizeOptions = [['all', '全部大小'], ['small', '不足 100 MB'], ['medium', '100 MB–1 GB'], ['large', '1 GB 以上']]
const modifiedOptions = [['all', '全部修改时间'], [7, '最近 7 天'], [30, '最近 30 天'], [365, '最近一年']]
const orderOptions = [['recent', '最近修改优先'], ['name', '按名称'], ['size', '最大优先'], ['duration', '最长优先']]
const kindName = kind => kind === 'collection' ? '收藏夹' : '标签'
const labelsOf = kind => labels.value.filter(label => label.kind === kind)
const currentLabel = computed(() => labels.value.find(label => label.id === labelId.value))
const allSelected = computed(() => videos.value.length > 0 && selected.value.length === videos.value.length)
const indexMessage = computed(() => {
  if (index.value.error) return index.value.error
  if (index.value.running) return ''
  if (index.value.stopped) return '已停止，已读取的信息会保留'
  if (index.value.failed) return `有 ${index.value.failed} 个视频无法读取时长，仍可按名称或大小查找`
  if (duration.value !== 'all') return '时长筛选使用已读取的时长。可点「补齐时长」读取其余视频。'
  return ''
})

function filterParams() {
  const durationRange = { short: { max_ms: 300000 }, medium: { min_ms: 300000, max_ms: 1800000 }, long: { min_ms: 1800000 } }
  const sizeRange = { small: { max_size: 100000000 }, medium: { min_size: 100000000, max_size: 1000000000 }, large: { min_size: 1000000000 } }
  return {
    q: keyword.value.trim() || undefined, page: page.value, label_id: labelId.value || undefined, sort: order.value,
    after_ms: modified.value === 'all' ? undefined : Date.now() - Number(modified.value) * 86400000,
    ...durationRange[duration.value], ...sizeRange[size.value],
  }
}

async function loadVideos() {
  if (disposed) return
  listRequest?.abort()
  const controller = new AbortController()
  listRequest = controller
  loading.value = true
  loadError.value = ''
  try {
    const { data } = await http.get(api, { params: filterParams(), signal: controller.signal, silent: true })
    if (controller.signal.aborted) return
    const result = data.data
    total.value = result.total
    pageSize.value = result.page_size
    const lastPage = Math.max(1, Math.ceil(result.total / result.page_size))
    if (page.value > lastPage) {
      page.value = lastPage
      return
    }
    videos.value = result.videos
    selected.value = selected.value.filter(id => videos.value.some(video => video.uuid === id))
  } catch (error) {
    if (!controller.signal.aborted) loadError.value = message(error, '无法读取视频列表')
  } finally {
    if (listRequest === controller) loading.value = false
  }
}

async function loadLabels() {
  try {
    const { data } = await http.get(api + '/labels')
    labels.value = data.data
  } catch { /* 已显示请求错误 */ }
}

function scheduleList() {
  clearTimeout(listTimer)
  listTimer = setTimeout(loadVideos, 160)
}

watch([keyword, duration, size, modified, order, labelId], () => {
  selected.value = []
  page.value = 1
  scheduleList()
})
watch(page, () => {
  selected.value = []
  scheduleList()
})

async function requestIndex(method) {
  try {
    const wasRunning = index.value.running
    const { data } = await http.request({ url: api + '/index', method, silent: method === 'get' })
    if (disposed) return
    index.value = data.data
    clearTimeout(indexTimer)
    if (index.value.running) indexTimer = setTimeout(() => requestIndex('get'), 1600)
    else if (wasRunning) loadVideos()
  } catch {
    if (method === 'get' && index.value.running && !disposed) {
      indexTimer = setTimeout(() => requestIndex('get'), 4000)
    }
  }
}

async function changeIndex(method) {
  if (indexBusy.value) return
  indexBusy.value = true
  try { await requestIndex(method) } finally { indexBusy.value = false }
}

onMounted(() => {
  document.documentElement.classList.toggle('dark', localStorage.getItem('theme') === 'dark')
  loadVideos()
  loadLabels()
  requestIndex('get')
})
onBeforeUnmount(() => {
  disposed = true
  clearTimeout(listTimer)
  clearTimeout(indexTimer)
  listRequest?.abort()
  previewRequest?.abort()
})

function selectVideo(id, checked) {
  selected.value = checked ? [...new Set([...selected.value, id])] : selected.value.filter(value => value !== id)
}
function selectPage(checked) {
  selected.value = checked ? videos.value.map(video => video.uuid) : []
}
function openLabelEditor(kind, label) {
  Object.assign(editor, { open: true, kind, id: label?.id ?? null, name: label?.name || '' })
}

async function saveLabel() {
  if (editor.busy || !editor.name.trim()) return
  editor.busy = true
  try {
    if (editor.id) await http.put(api + '/labels/' + editor.id, { name: editor.name })
    else {
      const { data } = await http.post(api + '/labels', { kind: editor.kind, name: editor.name })
      if (batch.open) batch.label = data.data.id
    }
    editor.open = false
    await Promise.all([loadLabels(), loadVideos()])
  } catch { /* 已显示请求错误 */ }
  finally { editor.busy = false }
}

async function deleteLabel(label) {
  try {
    await ElMessageBox.confirm(`删除「${label.name}」及其分类关联？视频文件会保留。`, '删除' + kindName(label.kind), {
      type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消',
    })
    await http.delete(api + '/labels/' + label.id)
    if (labelId.value === label.id) labelId.value = null
    await Promise.all([loadLabels(), loadVideos()])
  } catch { /* 取消或已显示请求错误 */ }
}

function openBatch() {
  Object.assign(batch, { open: true, label: labelId.value })
}
async function saveBatch(remove) {
  if (!batch.label || batch.busy || !selected.value.length) return
  batch.busy = true
  try {
    const { data } = await http.post(api + '/assignments', { videos: selected.value, label_id: batch.label, remove })
    ElMessage.success(`已更新 ${data.data.changed} 个视频`)
    batch.open = false
    selected.value = []
    await loadVideos()
  } catch { /* 已显示请求错误 */ }
  finally { batch.busy = false }
}

function message(error, fallback) {
  return error.response?.data?.message || fallback
}

async function showPreview(video, preferServer = false) {
  previewRequest?.abort()
  const controller = new AbortController()
  previewRequest = controller
  Object.assign(preview, { open: true, loading: true, video, sheet: null, error: '', onComputer: false, progressText: '' })
  try {
    if (!preferServer) {
      const response = await http.get(api + '/compute', { signal: controller.signal, silent: true }).catch(() => null)
      const state = response?.data.data
      if (state?.enabled && state.cpu_online && !state.disk_paused && !controller.signal.aborted) {
        preview.onComputer = true
        preview.sheet = await waitForComputerPreview(video, controller.signal)
        return
      }
    }
    const { data } = await http.post(`${api}/${video.uuid}/preview`, null, {
      signal: controller.signal, timeout: 65000, silent: true,
    })
    if (!controller.signal.aborted) preview.sheet = data.data
  } catch (error) {
    if (!controller.signal.aborted) preview.error = message(error, error.message || '读取速览失败，请重试')
  } finally {
    if (previewRequest === controller) preview.loading = false
  }
}

async function waitForComputerPreview(video, signal) {
  const endpoint = `${api}/compute/preview/${video.uuid}`
  let { data } = await http.post(endpoint, null, { signal, silent: true })
  while (!signal.aborted) {
    const result = data.data
    if (result.state === 'done') return result.preview
    if (result.state === 'failed' || result.state === 'idle') throw new Error(result.error || '电脑速览未完成，请重试')
    preview.progressText = result.state === 'running' ? '电脑正在生成速览…' : '等待电脑领取速览任务…'
    await new Promise(resolve => setTimeout(resolve, 1400))
    if (!signal.aborted) ({ data } = await http.get(endpoint, { signal, silent: true }))
  }
}

function closePreview() {
  previewRequest?.abort()
  previewRequest = null
}

const parentPath = path => path.slice(0, Math.max(0, path.lastIndexOf('/')))
function openDir(video) {
  router.push({ name: 'Files', query: { path: parentPath(video.path) || undefined } })
}
function play(video) {
  router.push({ name: 'Files', query: { path: parentPath(video.path) || undefined, video: video.uuid } })
}

const dateFormatter = new Intl.DateTimeFormat('zh-CN', { year: 'numeric', month: '2-digit', day: '2-digit' })
const formatDate = ms => dateFormatter.format(ms)
function formatSize(bytes) {
  if (bytes >= 1e9) return (bytes / 1e9).toFixed(1) + ' GB'
  if (bytes >= 1e6) return (bytes / 1e6).toFixed(1) + ' MB'
  if (bytes >= 1e3) return (bytes / 1e3).toFixed(1) + ' KB'
  return bytes + ' B'
}
function formatTime(ms) {
  const sec = Math.floor(ms / 1000)
  const minutes = Math.floor(sec / 60)
  const hour = Math.floor(minutes / 60)
  const pad = value => String(value).padStart(2, '0')
  return (hour ? hour + ':' + pad(minutes % 60) : minutes) + ':' + pad(sec % 60)
}
</script>

<style scoped>
.library {
  --library-bg: #f2f5f8;
  --poster-bg: #192435;
  --library-accent: #245f9f;
  min-height: 100vh;
  background: var(--library-bg);
  color: var(--el-text-color-primary);
}
:global(html.dark) .library {
  --library-bg: #151a20;
  --poster-bg: #10171e;
  --library-accent: #89b6ec;
}
.library-header {
  background: var(--el-bg-color);
  border-bottom: 1px solid var(--el-border-color-light);
}
.library-bar {
  height: 60px; max-width: 1520px; padding: 0 26px; margin: auto;
  display: flex; align-items: center; gap: 16px;
}
.back-link {
  display: inline-flex; align-items: center; gap: 5px; text-decoration: none;
  color: var(--el-text-color-regular); font-size: 14px; white-space: nowrap;
}
.back-link:hover { color: var(--library-accent); }
.header-separator { width: 1px; height: 21px; background: var(--el-border-color); }
.library-bar h1 { font-size: 19px; font-weight: 650; white-space: nowrap; }
.similar-link { font-size: 13px; white-space: nowrap; color: var(--library-accent); text-decoration: none; }
.similar-link:hover { text-decoration: underline; }
.index-control { display: flex; align-items: center; gap: 10px; margin-left: auto; }
.index-status { font-size: 12px; color: var(--el-text-color-secondary); }
.library-layout {
  max-width: 1520px; margin: auto; padding: 24px 26px;
  display: grid; grid-template-columns: 196px minmax(0, 1fr); gap: 28px;
}
.shelf {
  align-self: start; background: var(--el-bg-color); padding: 12px;
  border: 1px solid var(--el-border-color-light); border-radius: 10px;
}
.shelf-section { border-top: 1px solid var(--el-border-color-lighter); margin-top: 13px; padding-top: 10px; }
.shelf-heading {
  display: flex; align-items: center; justify-content: space-between; padding: 0 8px 4px;
}
.shelf-heading h2 { color: var(--el-text-color-secondary); font-size: 12px; font-weight: 600; }
.shelf-item {
  width: 100%; min-height: 35px; display: flex; align-items: center; gap: 8px; padding: 0 8px;
  color: var(--el-text-color-regular); background: none; border: 0; border-radius: 6px; text-align: left;
  cursor: pointer; font: inherit; font-size: 13px;
}
.shelf-item span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.shelf-item:hover, .shelf-item.active { color: var(--library-accent); background: var(--el-color-primary-light-9); }
.section-heading { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 16px; }
.section-heading h2 { font-size: 25px; font-weight: 650; overflow-wrap: anywhere; }
.section-heading p { font-size: 13px; color: var(--el-text-color-secondary); margin-top: 4px; }
.library-filters { display: grid; grid-template-columns: minmax(165px, 1.65fr) repeat(4, minmax(105px, 1fr)); gap: 9px; }
.mobile-label { display: none; }
.index-note { margin-top: 10px; font-size: 12px; color: var(--el-text-color-secondary); }
.selection-bar { display: flex; align-items: center; gap: 12px; min-height: 48px; font-size: 12px; color: var(--el-text-color-secondary); }
.result-area { min-height: 140px; }
.video-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(min(100%, 228px), 1fr)); gap: 15px; }
.video-card {
  min-width: 0; overflow: hidden; border-radius: 9px; display: flex; flex-direction: column;
  border: 1px solid var(--el-border-color-light); background: var(--el-bg-color);
}
.video-card.selected { border-color: var(--el-color-primary); }
.poster {
  aspect-ratio: 16 / 9; width: 100%; position: relative; display: grid; place-items: center;
  color: #8798ad; border: 0; background: var(--poster-bg); overflow: hidden; cursor: pointer;
}
.poster img { width: 100%; height: 100%; position: absolute; object-fit: contain; }
.poster-placeholder { font-size: 33px; }
.poster-play {
  position: absolute; left: 8px; bottom: 8px; display: grid; place-items: center;
  color: white; background: #0f1827c2; border-radius: 5px; padding: 4px; font-size: 18px;
}
.duration {
  position: absolute; right: 8px; bottom: 8px; border-radius: 4px;
  background: #0f1827e8; color: white; padding: 3px 5px; font: 12px ui-monospace, monospace;
  font-variant-numeric: tabular-nums;
}
.card-body { padding: 10px 11px 4px; display: flex; flex-direction: column; flex: 1; }
.card-body h3 { font-size: 14px; font-weight: 620; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.video-path {
  display: flex; align-items: center; gap: 4px; margin: 5px 0 7px; max-width: 100%;
  font-size: 12px; background: none; border: 0; color: var(--el-text-color-secondary); cursor: pointer;
}
.video-path:hover { color: var(--library-accent); }
.video-path span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.file-meta { display: flex; flex-wrap: wrap; gap: 4px 8px; font-size: 12px; color: var(--el-text-color-secondary); }
.card-labels { display: flex; flex-wrap: wrap; gap: 4px; margin-top: 7px; }
.card-labels button {
  max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  font-size: 11px; background: var(--el-fill-color-light); border: 0; padding: 3px 6px;
  color: var(--el-text-color-regular); border-radius: 4px; cursor: pointer;
}
.card-labels button.collection { color: var(--library-accent); background: var(--el-color-primary-light-9); }
.card-actions { display: flex; align-items: center; justify-content: space-between; margin-top: auto; padding-top: 4px; }
.library-pagination { justify-content: center; margin-top: 18px; }
.catalog-add { display: flex; padding-bottom: 8px; }
.catalog-row { display: flex; align-items: center; justify-content: space-between; gap: 10px; border-top: 1px solid var(--el-border-color-lighter); min-height: 38px; overflow-wrap: anywhere; }
.catalog-actions { flex-shrink: 0; }
.label-type { font-size: 12px; color: var(--el-text-color-secondary); margin-right: 6px; }
.batch-summary { margin-bottom: 12px; }
.batch-select { width: 100%; }
.preview-loading { display: grid; place-items: end center; min-height: 135px; padding: 11px; }
.preview-error { display: grid; gap: 10px; justify-items: start; }
.contact-sheet { position: relative; background: var(--poster-bg); border-radius: 6px; overflow: hidden; }
.contact-sheet.portrait { max-width: 460px; margin-inline: auto; }
.contact-sheet img { display: block; width: 100%; }
.contact-times { position: absolute; inset: 0; display: grid; grid-template: repeat(2, 1fr) / repeat(3, 1fr); list-style: none; }
.contact-times li { display: flex; align-items: flex-end; justify-content: flex-end; padding: 4px; }
.contact-times li:not(:nth-child(3n)) { border-right: 1px solid #ffffff2a; }
.contact-times li:nth-child(-n + 3) { border-bottom: 1px solid #ffffff2a; }
.contact-times span { padding: 2px 4px; border-radius: 3px; color: white; background: #101923ec; font: 12px ui-monospace, monospace; }
@media (max-width: 1000px) {
  .library-layout { grid-template-columns: minmax(0, 1fr); gap: 0; }
  .shelf { display: none; }
  .mobile-label { display: block; }
  .library-filters { grid-template-columns: repeat(3, minmax(0, 1fr)); }
}
@media (max-width: 560px) {
  .library-bar { height: 52px; padding: 0 12px; gap: 9px; }
  .library-bar h1 { font-size: 16px; }
  .index-control { gap: 5px; }
  .index-status { font-size: 11px; }
  .library-layout { padding: 14px 10px; }
  .section-heading { margin-bottom: 11px; }
  .section-heading h2 { font-size: 20px; }
  .section-heading .el-button { padding: 8px; font-size: 12px; }
  .library-filters { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 6px; }
  .video-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
  .card-body { padding: 7px 7px 3px; }
  .card-body h3 { font-size: 13px; }
}
</style>
