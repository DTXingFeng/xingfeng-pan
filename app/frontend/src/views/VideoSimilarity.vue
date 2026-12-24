<template>
  <main class="comparison">
    <header class="comparison-header">
      <router-link to="/videos"><el-icon><ArrowLeft /></el-icon> 视频库</router-link>
      <span class="divider" />
      <h1>相似视频</h1>
    </header>

    <div class="comparison-body">
      <div v-if="!ready" class="initial" v-loading="true" />
      <el-alert v-else-if="fetchError" :title="fetchError" type="error" :closable="false" show-icon />
      <el-alert v-else-if="!status.enabled" title="电脑算力未启用" type="info" :closable="false" show-icon>
        <p>在树莓派的 config.yaml 设置独立的 worker_token，即可启用网页扫描。</p>
      </el-alert>

      <template v-else>
        <section class="scan-panel">
          <div class="scan-title">
            <div>
              <h2>增量扫描</h2>
              <p>{{ scanSummary }}</p>
            </div>
            <div class="worker-states" aria-label="电脑工作槽">
              <span :class="{ online: status.cpu_online }"><i /> CPU {{ status.cpu_online ? '在线' : '离线' }}</span>
              <span :class="{ online: status.gpu_online && status.limits?.gpu !== 0 }"><i /> GPU {{ status.limits?.gpu === 0 ? '已停用' : status.gpu_online ? '在线' : '离线' }}</span>
            </div>
          </div>
          <el-progress v-if="status.total" :percentage="progress" :stroke-width="6" />
          <div v-if="status.total" class="scan-counts">
            <span>已提取 {{ status.done }} / {{ status.total }}</span>
            <span v-if="status.cached">复用缓存 {{ status.cached }} 个</span>
            <span v-if="status.working">电脑处理中 {{ status.working }}</span>
            <span v-if="status.queued">待处理 {{ status.queued }}</span>
            <span v-if="status.phase === 'match'">已比较 {{ status.compared }} / {{ status.done }}</span>
            <el-button v-if="status.failed" link type="danger" @click="showFailures">{{ status.failed }} 个失败</el-button>
          </div>
          <div class="scan-actions">
            <el-button v-if="!browserActive && status.state !== 'paused'" type="primary" :loading="busy" @click="browserScan">用本浏览器扫描</el-button>
            <span v-if="browserActive">浏览器扫描中，请保持此页打开</span>
            <el-button
              v-if="startable" type="primary" :icon="VideoPlay" :loading="busy"
              @click="change('start')"
            >用桌面工作端扫描</el-button>
            <el-button v-if="status.state === 'running'" :icon="VideoPause" :loading="busy" @click="change('pause')">暂停领新任务</el-button>
            <el-button v-if="status.state === 'paused'" type="primary" :icon="VideoPlay" :loading="busy" @click="change('resume')">继续扫描</el-button>
            <el-button v-if="!startable" text :disabled="busy" @click="cancelRun">取消本轮</el-button>
          </div>
          <el-alert v-if="status.disk_paused" type="warning" title="服务器磁盘余量不足。释放空间后电脑可继续领取。" :closable="false" />
          <el-alert v-else-if="status.scan_error" type="warning" :title="status.scan_error" :closable="false" />

          <div v-if="status.limits" class="resources">
            <h3>电脑资源</h3>
            <form class="resource-controls" @submit.prevent="saveLimits">
              <label for="cpu-slots">CPU 并发上限</label>
              <el-input-number id="cpu-slots" v-model="cpuLimit" :min="1" :max="16" :precision="0" size="small" />
              <label for="gpu-slots">GPU 并发上限</label>
              <el-input-number id="gpu-slots" v-model="gpuLimit" :min="0" :max="8" :precision="0" size="small" />
              <el-button native-type="submit" size="small" :disabled="!limitsChanged" :loading="savingLimits">应用</el-button>
            </form>
            <p v-if="status.desktop">
              CPU 正在处理 {{ status.desktop.cpu_active }} 个 · GPU 正在处理 {{ status.desktop.gpu_active }} 个
              · 内存上限 {{ status.desktop.memory_mib }} MiB
            </p>
            <p v-if="pressureMessage">{{ pressureMessage }}</p>
            <p v-else>根据电脑余量自动领任务。GPU 设为 0 可停用，降低上限会让已有任务自然完成。</p>
          </div>
        </section>

        <section class="result-section">
          <el-alert v-if="trashReport" :title="trashReport.title" :type="trashReport.failed.length ? 'warning' : 'success'" show-icon
            @close="trashReport = null">
            <p v-for="item in trashReport.failed" :key="item.uuid">{{ item.name }}：{{ item.error }}</p>
          </el-alert>
          <div class="result-heading">
            <div>
              <h2>匹配候选</h2>
              <p>按内容指纹和时间顺序匹配，候选需要人工核对。</p>
            </div>
            <div class="result-filters">
              <el-select v-model="kind" aria-label="匹配类型">
                <el-option v-for="[value, label] in kinds" :key="value" :value="value" :label="label" />
              </el-select>
              <el-select v-if="kind === 'groups'" v-model="reviewFilter" aria-label="整理进度">
                <el-option label="待确认的组" value="pending" />
                <el-option label="已整理的组" value="reviewed" />
                <el-option label="全部组" value="" />
              </el-select>
            </div>
          </div>
          <div v-if="kind === 'groups' && groups.length" class="matched-list">
            <article v-for="group in groups" :key="group.reference.uuid" class="match group">
              <div class="match-title">
                <strong class="same">{{ group.links.length + 1 }} 个版本</strong>
                <span>{{ group.pending ? `${group.pending} 个待确认` : '已整理' }}</span>
              </div>
              <ul class="group-members">
                <li v-for="file in groupFiles(group).slice(0, 6)" :key="file.uuid">
                  <span :title="file.path">{{ file.name }}</span>
                  <small>{{ reviewLabels[file.review] }}</small>
                </li>
              </ul>
              <div class="match-actions">
                <el-button text type="primary" size="small" @click="compareGroup(group)">对照并整理</el-button>
                <el-button text type="danger" size="small" @click="chooseGroupForTrash(group)">批量回收</el-button>
              </div>
            </article>
          </div>
          <div v-else-if="kind !== 'groups' && pairs.length" class="matched-list">
            <article v-for="pair in pairs" :key="pair.a + pair.b" class="match">
              <div class="match-title">
                <strong :class="pair.kind">{{ labelFor(pair.kind) }}</strong>
                <span>{{ pair.frames }} 个匹配采样点</span>
              </div>
              <div class="match-files">
                <div v-for="side in matchSides(pair)" :key="side.file.uuid" class="match-file">
                  <button type="button" class="match-thumb" :aria-label="'播放 ' + side.file.name" @click="play(side)">
                    <img v-if="side.file.cover && !missing[side.file.cover]" :src="side.file.cover" alt="" loading="lazy" @error="missing[side.file.cover] = true" />
                    <el-icon v-else><Film /></el-icon>
                    <span><el-icon><VideoPlay /></el-icon></span>
                  </button>
                  <div class="match-info">
                    <h3 :title="side.file.name">{{ side.file.name }}</h3>
                    <p :title="side.file.path">{{ folder(side.file.path) || '根目录' }}</p>
                    <div class="times">
                      <span>{{ time(side.start) }}–{{ time(side.end) }}</span>
                      <small>全片 {{ time(side.file.duration_ms) }}</small>
                      <small v-if="side.file.review !== 'pending'">{{ reviewLabels[side.file.review] }}</small>
                    </div>
                  </div>
                </div>
              </div>
              <div class="match-actions">
                <el-button text type="primary" size="small" @click="comparison = [pair]">对照并整理</el-button>
                <el-button text type="danger" size="small" @click="chooseForTrash([pair])">选择回收</el-button>
              </div>
            </article>
          </div>
          <el-empty v-else :description="emptyMessage" :image-size="76" />
          <el-pagination v-if="total > 24" v-model:current-page="page" :page-size="24" :total="total" :pager-count="5" layout="prev, pager, next" />
        </section>

        <VideoComparison v-if="comparison.length" :pairs="comparison" :marking="marking" @close="comparison = []"
          @review="saveReview" @trash="chooseForTrash" />

        <el-dialog
          v-model="trashOpen" title="选择要回收的视频" width="min(540px, 92vw)"
          :show-close="!trashing" :close-on-click-modal="!trashing" :close-on-press-escape="!trashing"
        >
          <p class="trash-summary">已选 {{ trashUUIDs.length }} / {{ trashChoices.length }} 个，未勾选的视频会保留。可从回收站恢复。</p>
          <el-alert v-if="trashUUIDs.length === trashChoices.length" title="已选中全部版本，回收后本组将没有可用视频。" type="warning" :closable="false" />
          <el-checkbox-group v-model="trashUUIDs" class="trash-choices" aria-label="要回收的视频" :disabled="trashing" :max="128">
            <el-checkbox v-for="file in trashChoices" :key="file.uuid" :value="file.uuid" border>
              <strong>{{ file.name }}</strong>
              <small>{{ folder(file.path) || '根目录' }} · {{ time(file.duration_ms) }} · {{ reviewLabels[file.review] }}</small>
            </el-checkbox>
          </el-checkbox-group>
          <template #footer>
            <el-button :disabled="trashing" @click="trashOpen = false">取消</el-button>
            <el-button type="danger" :disabled="!trashUUIDs.length" :loading="trashing" @click="trashChosenVideos">回收所选（{{ trashUUIDs.length }}）</el-button>
          </template>
        </el-dialog>

        <el-dialog v-model="failureOpen" title="扫描失败" width="min(560px, 92vw)">
          <el-empty v-if="!failures.length" description="暂无失败记录" :image-size="60" />
          <div v-for="file in failures" :key="file.file" class="failure">
            <strong>{{ file.name }}</strong>
            <span>{{ file.error }}</span>
          </div>
          <p v-if="status.failed > failures.length">显示前 {{ failures.length }} 项。重新扫描会保留已成功的指纹。</p>
        </el-dialog>
      </template>
    </div>
  </main>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ArrowLeft, Film, VideoPlay, VideoPause } from '@element-plus/icons-vue'
import http from '../utils/request.js'
import VideoComparison from '../components/VideoComparison.vue'
import { comparisonVersions, folder, time, reviewLabels } from '../utils/videoComparison.js'

import { runBrowserScanner } from '../utils/browserScanner.js'

const browserActive = ref(false)
let browserController
async function browserScan() {
  if (browserActive.value) return
  browserActive.value = true
  const controller = new AbortController()
  browserController = controller
  try {
    if (startable.value) await change('start')
    if (disposed || status.value.state !== 'running') return
    await runBrowserScanner(controller.signal, () => status.value.limits?.cpu, () => status.value.state === 'running')
  } catch (error) {
    if (!controller.signal.aborted) ElMessage.error(error.message)
  } finally {
    controller.abort()
    browserActive.value = false
  }
}

const api = '/api/video-library/compute'
const router = useRouter()
const status = ref({})
const ready = ref(false)
const busy = ref(false)
const fetchError = ref('')
const failures = ref([])
const failureOpen = ref(false)
const pairs = ref([])
const groups = ref([])
const total = ref(0)
const page = ref(1)
const kind = ref('groups')
const reviewFilter = ref('pending')
const missing = reactive({})
const cpuLimit = ref()
const gpuLimit = ref()
const savingLimits = ref(false)
const trashOpen = ref(false)
const trashPairs = ref([])
const trashChoices = computed(() => comparisonVersions(trashPairs.value).map(side => side.file))
const trashUUIDs = ref([])
const trashing = ref(false)
const trashReport = ref(null)
const comparison = ref([])
const marking = ref('')
let timer
let disposed = false
let listRequest
let requestInFlight = false

const kinds = [['groups', '疑似同源分组'], ['', '全部配对'], ['same', '疑似同源配对'], ['overlap', '片段重合'], ['scene', '画面相似']]
const labelFor = value => kinds.find(([key]) => key === value)?.[1] || '匹配'
const startable = computed(() => !['running', 'paused'].includes(status.value.state))
const limitsChanged = computed(() => Number.isInteger(cpuLimit.value) && Number.isInteger(gpuLimit.value) &&
  (status.value.limits?.cpu !== cpuLimit.value || status.value.limits?.gpu !== gpuLimit.value))
const resourceReasons = {
  memory_monitor: '暂时读不到系统内存用量',
  memory_pressure: '系统可用内存偏低',
  memory_budget: '进程组内存预算已分配给当前任务',
  cpu_pressure: 'CPU 负载较高',
  gpu_unavailable: '电脑未启用 NVIDIA 硬解',
  gpu_monitor: '暂时读不到显卡用量',
  vram_pressure: '空闲显存不足',
  gpu_pressure: '显卡负载较高',
}
const pressureMessage = computed(() => {
  const desktop = status.value.desktop
  if (!desktop) return ''
  const cpu = resourceReasons[desktop.cpu_blocked]
  const gpu = status.value.limits.gpu > 0 && resourceReasons[desktop.gpu_blocked]
  if (cpu && cpu === gpu) return `暂缓领新任务，${cpu}。`
  return [cpu && `CPU 暂缓领任务，${cpu}。`, gpu && `GPU 暂缓领任务，${gpu}。`].filter(Boolean).join(' ')
})
const progress = computed(() => Math.max(0, Math.min(100,
  Math.round(100 * (status.value.done + status.value.failed + status.value.compared) /
    Math.max(1, status.value.total * 2 - status.value.failed)),
)))
const emptyMessage = computed(() => {
  if (status.value.state === 'idle') return '扫描后显示匹配候选'
  return kind.value === 'groups' && reviewFilter.value === 'pending' ? '没有待确认的同源组' : '当前没有符合条件的候选'
})
const scanSummary = computed(() => {
  switch (status.value.state) {
    case 'running':
      if (!status.value.cpu_online && !status.value.gpu_online) return '队列已保存，等待电脑上线'
      return status.value.phase === 'match' ? '正在比较已提取的指纹' : '正在提取画面指纹'
    case 'paused': return '已暂停领新任务，正在处理的文件可以完成'
    case 'done': return '本轮已结束。再次扫描会保留已有结果，只处理新增或变化的视频'
    case 'failed': return '本轮中断。再次扫描会复用指纹和已完成的比较结果'
    case 'cancelled': return '本轮已取消，已保存的指纹和比较结果仍可复用'
    default: return '电脑通过内网读取视频，在本机提取指纹和速览'
  }
})

async function loadResults() {
  listRequest?.abort()
  const controller = new AbortController()
  listRequest = controller
  try {
    const groupMode = kind.value === 'groups'
    const { data } = await http.get(api + (groupMode ? '/groups' : '/matches'), {
      params: { ...(groupMode ? { review: reviewFilter.value } : { kind: kind.value }), page: page.value },
      signal: controller.signal, silent: true,
    })
    if (controller.signal.aborted) return
    if (groupMode) groups.value = data.data.groups
    else pairs.value = data.data.pairs
    total.value = data.data.total
    const lastPage = Math.max(1, Math.ceil(total.value / data.data.page_size))
    if (page.value > lastPage) page.value = lastPage
  } catch (error) {
    if (!controller.signal.aborted) fetchError.value = error.response?.data?.message || '无法读取匹配候选'
  }
}

async function refresh() {
  if (disposed || requestInFlight) return
  requestInFlight = true
  try {
    const previous = status.value
    const { data } = await http.get(api, { silent: true })
    if (disposed) return
    const wasError = !!fetchError.value
    fetchError.value = ''
    status.value = data.data
    if (status.value.enabled && (wasError || previous.state !== status.value.state ||
        previous.matches !== status.value.matches || previous.compared !== status.value.compared)) {
      await loadResults()
    }
  } catch (error) {
    if (!disposed) fetchError.value = error.response?.data?.message || '无法读取扫描状态'
  } finally {
    requestInFlight = false
    if (!disposed) {
      ready.value = true
      timer = setTimeout(refresh, status.value.state === 'running' ? 1600 : 3600)
    }
  }
}

async function change(action) {
  if (busy.value) return
  busy.value = true
  try {
    const { data } = await http.post(api + '/run', { action })
    status.value = data.data
    await loadResults()
  } catch { /* 请求错误已显示 */ }
  finally { busy.value = false }
}

async function saveLimits() {
  if (savingLimits.value || !limitsChanged.value) return
  savingLimits.value = true
  try {
    const { data } = await http.post(api + '/resources', { cpu: cpuLimit.value, gpu: gpuLimit.value })
    status.value = { ...status.value, limits: data.data }
  } catch { /* 请求错误已显示 */ }
  finally { savingLimits.value = false }
}

async function cancelRun() {
  try {
    await ElMessageBox.confirm('取消本轮后，已保存的指纹和比较结果仍可用于下一次扫描。', '取消扫描', {
      type: 'warning', confirmButtonText: '取消扫描', cancelButtonText: '保留任务',
    })
    await change('cancel')
  } catch { /* 用户关闭确认框 */ }
}

async function showFailures() {
  try {
    const { data } = await http.get(api + '/failures')
    failures.value = data.data
    failureOpen.value = true
  } catch { /* 请求错误已显示 */ }
}

function chooseForTrash(pairs) {
  trashPairs.value = pairs
  trashUUIDs.value = []
  trashOpen.value = true
}

const groupFiles = group => [group.reference, ...group.links.map(link => link.file)]

const groupPairs = group => group.links.map(link => ({ ...link, left: group.reference, right: link.file }))
const compareGroup = group => { comparison.value = groupPairs(group) }
const chooseGroupForTrash = group => chooseForTrash(groupPairs(group))

async function saveReview(file, review) {
  if (marking.value) return
  marking.value = file.uuid
  try {
    await http.post(api + '/review', { uuid: file.uuid, version: file.version, review })
    file.review = review
    await loadResults()
  } catch (error) {
    if (error.response?.status === 409) {
      comparison.value = []
      await loadResults()
    }
  } finally {
    marking.value = ''
  }
}

async function trashChosenVideos() {
  if (!trashOpen.value || trashing.value || !trashUUIDs.value.length) return
  const items = trashUUIDs.value.map(uuid => {
    const selected = trashChoices.value.find(file => file.uuid === uuid)
    const pair = trashPairs.value.find(({ a, b }) => a === uuid || b === uuid)
    return selected && pair ? { a: pair.a, b: pair.b, uuid, path: selected.path, version: selected.version } : null
  })
  if (items.some(item => !item)) return
  trashing.value = true
  try {
    const { data } = await http.post(api + '/matches/trash-batch', { items })
    const results = data.data.results
    const succeeded = results.filter(item => item.success).length
    const failed = results.filter(item => !item.success).map(item => ({ ...item,
      name: trashChoices.value.find(file => file.uuid === item.uuid)?.name || item.uuid,
    }))
    trashReport.value = { title: `已回收 ${succeeded} 个视频${failed.length ? `，${failed.length} 个失败` : ''}`, failed }
    trashOpen.value = false
    comparison.value = []
    if (!failed.length) ElMessage.success(`已将 ${succeeded} 个视频移入回收站`)
    await loadResults()
  } catch (error) {
    if (error.response?.status === 409) {
      trashOpen.value = false
      comparison.value = []
      await loadResults()
    }
  } finally {
    trashing.value = false
  }
}

watch([kind, reviewFilter], () => {
  if (page.value !== 1) page.value = 1
  else loadResults()
})
watch(page, loadResults)
watch(() => status.value.limits, (limits, previous) => {
  if (!limits) return
  if (!previous || cpuLimit.value === previous.cpu) cpuLimit.value = limits.cpu
  if (!previous || gpuLimit.value === previous.gpu) gpuLimit.value = limits.gpu
})
onMounted(() => {
  document.documentElement.classList.toggle('dark', localStorage.getItem('theme') === 'dark')
  refresh()
})
onBeforeUnmount(() => {
  disposed = true
  browserController?.abort()
  clearTimeout(timer)
  listRequest?.abort()
})

const matchSides = pair => [
  { file: pair.left, start: pair.start_a, end: pair.end_a },
  { file: pair.right, start: pair.start_b, end: pair.end_b },
]
function play(side) {
  router.push({ name: 'Files', query: { path: folder(side.file.path) || undefined, video: side.file.uuid, at: Math.floor(side.start / 1000) } })
}
</script>

<style scoped>
.comparison { min-height: 100vh; background: var(--el-bg-color-page); color: var(--el-text-color-primary); }
.comparison-header {
  min-height: 58px; display: flex; align-items: center; gap: 14px; padding: 0 max(18px, calc((100% - 1200px) / 2));
  background: var(--el-bg-color); border-bottom: 1px solid var(--el-border-color-light); white-space: nowrap;
}
.comparison-header a { display: flex; align-items: center; gap: 5px; font-size: 14px; color: var(--el-text-color-regular); text-decoration: none; }
.comparison-header a:hover { color: var(--el-color-primary); }
.comparison-header h1 { font-size: 19px; }
.divider { width: 1px; height: 20px; background: var(--el-border-color-light); }
.comparison-body { max-width: 1236px; margin: auto; padding: 22px 18px; }
.initial { min-height: 150px; }
.scan-panel, .match { background: var(--el-bg-color); border: 1px solid var(--el-border-color-light); border-radius: 9px; }
.scan-panel { padding: 16px; }
.scan-panel .el-alert { margin-top: 12px; }
.scan-title, .result-heading { display: flex; justify-content: space-between; gap: 10px; align-items: center; margin-bottom: 14px; }
.scan-title h2, .result-heading h2 { font-size: 19px; }
.scan-title p, .result-heading p { margin-top: 4px; color: var(--el-text-color-secondary); font-size: 13px; }
.worker-states, .scan-counts, .scan-actions { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 14px; }
.worker-states span { color: var(--el-text-color-secondary); font-size: 12px; white-space: nowrap; }
.worker-states i { display: inline-block; width: 6px; height: 6px; border-radius: 50%; background: var(--el-color-info); vertical-align: 1px; }
.worker-states .online i { background: var(--el-color-success); }
.scan-counts { margin-top: 5px; color: var(--el-text-color-secondary); font-size: 13px; }
.scan-actions { margin-top: 12px; }
.scan-actions .el-button + .el-button { margin-left: 0; }
.resources { border-top: 1px solid var(--el-border-color-light); margin-top: 16px; padding-top: 12px; }
.resources h3 { font-size: 14px; }
.resource-controls { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; margin: 8px 0; }
.resource-controls label, .resources p { font-size: 12px; color: var(--el-text-color-secondary); }
.resources p + p { margin-top: 4px; }
.result-section { margin-top: 24px; }
.result-filters { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.result-filters .el-select { width: 145px; }
.matched-list { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
.match { padding: 11px; min-width: 0; }
.match-title { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; gap: 7px; color: var(--el-text-color-secondary); font-size: 12px; }
.match-title strong { border-radius: 4px; padding: 3px 6px; background: var(--el-fill-color); color: var(--el-text-color-regular); }
.match-title strong.same { color: var(--el-color-primary); background: var(--el-color-primary-light-9); }
.match-title strong.overlap { color: var(--el-color-warning); background: var(--el-color-warning-light-9); }
.match-files { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
.match-file { min-width: 0; background: var(--el-fill-color-lighter); border-radius: 6px; overflow: hidden; }
.match-thumb {
  width: 100%; aspect-ratio: 16/9; display: grid; place-items: center; position: relative; overflow: hidden;
  background: #1c2735; color: #d2deee; border: 0; font-size: 24px; cursor: pointer;
}
.match-thumb img { width: 100%; height: 100%; position: absolute; object-fit: contain; }
.match-thumb span { position: absolute; bottom: 7px; left: 7px; display: grid; padding: 3px; border-radius: 5px; background: #0f1827d9; font-size: 18px; }
.match-info { padding: 8px; }
.match-info h3, .match-info p { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.match-info h3 { font-size: 13px; }
.match-info p { font-size: 12px; color: var(--el-text-color-secondary); margin: 3px 0 5px; }
.times { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; font-variant-numeric: tabular-nums; }
.times span { font: 12px ui-monospace, monospace; color: var(--el-color-primary); }
.times small { color: var(--el-text-color-secondary); }
.match-actions { display: flex; justify-content: flex-end; margin-top: 5px; }
.group-members { display: grid; gap: 5px; list-style: none; }
.group-members li { display: flex; justify-content: space-between; gap: 10px; font-size: 13px; padding: 6px 8px; background: var(--el-fill-color-lighter); border-radius: 4px; }
.group-members li span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.group-members li small { flex: none; color: var(--el-text-color-secondary); }
.trash-choices { display: grid; width: 100%; gap: 10px; }
.trash-summary { margin-bottom: 12px; font-size: 13px; color: var(--el-text-color-secondary); }
.trash-choices { margin-top: 12px; max-height: 50vh; overflow-y: auto; }
.trash-choices .el-checkbox { height: auto; margin: 0; min-width: 0; padding: 10px 12px; white-space: normal; }
.trash-choices :deep(.el-checkbox__label) { min-width: 0; white-space: normal; }
.trash-choices strong, .trash-choices small { display: block; overflow-wrap: anywhere; }
.trash-choices small { margin-top: 4px; color: var(--el-text-color-secondary); }
.el-pagination { justify-content: center; margin-top: 16px; }
.failure { display: grid; gap: 4px; padding: 8px 0; overflow-wrap: anywhere; border-bottom: 1px solid var(--el-border-color-lighter); }
.failure span { color: var(--el-text-color-secondary); font-size: 12px; }
@media (max-width: 850px) { .matched-list { grid-template-columns: minmax(0, 1fr); } }
@media (max-width: 520px) {
  .comparison-body { padding: 12px 8px; }
  .scan-panel { padding: 11px; }
  .scan-title { align-items: flex-start; }
  .worker-states { flex-direction: column; gap: 4px; align-items: flex-end; }
  .result-heading { flex-wrap: wrap; }
  .result-filters .el-select { width: 132px; }
}
</style>
