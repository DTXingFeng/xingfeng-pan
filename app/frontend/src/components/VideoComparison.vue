<template>
  <el-dialog :model-value="true" title="视频对照" width="min(1320px, 96vw)" @close="emit('close')">
    <fieldset v-if="versions.length > 2" class="version-picker">
      <legend>对照版本（{{ shown.length }} / {{ versions.length }}）</legend>
      <el-checkbox-group v-model="shown" aria-label="显示的对照版本">
        <el-checkbox v-for="side in versions" :key="side.file.uuid" :value="side.file.uuid" :title="side.file.path">
          {{ side.file.name }}{{ side.reference ? '（基准）' : '' }}
        </el-checkbox>
      </el-checkbox-group>
      <el-button v-if="shown.length < versions.length" text size="small" @click="showAll">显示全部</el-button>
    </fieldset>
    <div class="comparison-tools">
      <el-button :icon="VideoPlay" :disabled="!canPlayTogether" @click="playTogether">从匹配处同时播放</el-button>
      <el-button :icon="VideoPause" :disabled="!sides.length" @click="pauseAll">同时暂停</el-button>
      <span v-if="sides.length >= 2 && !canPlayTogether" class="alignment-hint">{{ alignmentHint }}</span>
    </div>
    <div v-if="sides.length" class="comparison-panes" :class="{ multi: sides.length > 2 }">
      <section v-for="side in sides" :key="side.file.uuid" class="comparison-pane">
        <h3>{{ side.file.name }}</h3>
        <p class="video-path">{{ folder(side.file.path) || '根目录' }}</p>
        <div class="video-details">
          <span>{{ time(side.file.duration_ms) }}</span>
          <span v-if="side.file.width && side.file.height">{{ side.file.width }} × {{ side.file.height }}</span>
          <span>{{ fileSize(side.file.size) }}</span>
        </div>
        <video
          v-if="!failed[side.file.uuid]" :key="side.file.uuid + !!remux[side.file.uuid]" :ref="node => setPlayer(side.file.uuid, node)"
          :src="videoUrl(side.file)" :aria-label="'播放 ' + side.file.name" controls muted playsinline preload="none"
          @loadedmetadata="align($event.target, side)" @error="playbackError(side.file.uuid)"
        />
        <div v-else class="playback-error">浏览器无法播放此版本</div>
        <div class="pane-actions">
          <span v-if="side.reference && versions.length > 2">对照基准</span>
          <span v-else>匹配 {{ time(side.start) }}–{{ time(side.end) }}</span>
          <a :href="playerLink(side)" target="_blank" rel="noopener">打开播放器</a>
        </div>
        <div class="review-control">
          <label :for="'review-' + side.file.uuid">整理标记</label>
          <el-select :id="'review-' + side.file.uuid" :model-value="side.file.review" :disabled="!!marking"
            @change="review => emit('review', side.file, review)">
            <el-option label="待确认" value="pending" />
            <el-option label="保留" value="keep" />
            <el-option label="忽略" value="ignore" />
          </el-select>
        </div>
      </section>
    </div>
    <el-empty v-else description="勾选要对照的视频" :image-size="64" />
    <template #footer>
      <el-button text type="danger" @click="recycle">选择并批量回收</el-button>
      <el-button @click="emit('close')">关闭对照</el-button>
    </template>
  </el-dialog>
</template>

<script setup>
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { VideoPause, VideoPlay } from '@element-plus/icons-vue'
import { comparisonStartTimes, comparisonVersions, folder, time } from '../utils/videoComparison.js'

const props = defineProps({
  pairs: { type: Array, required: true },
  marking: { type: String, default: '' },
})
const emit = defineEmits(['close', 'review', 'trash'])
const router = useRouter()
const players = new Map()
const remux = reactive({})
const failed = reactive({})
const versions = computed(() => comparisonVersions(props.pairs))
const shown = ref(versions.value.slice(0, 6).map(side => side.file.uuid))
const sides = computed(() => {
  const ids = new Set(shown.value)
  return versions.value.filter(side => ids.has(side.file.uuid))
})
const startTimes = computed(() => comparisonStartTimes(sides.value))
const canPlayTogether = computed(() => !!startTimes.value && sides.value.every(({ file }) => !remux[file.uuid] && !failed[file.uuid]))
const alignmentHint = computed(() => startTimes.value ? '部分版本需单独播放或用播放器打开' : '所选版本没有共同的匹配时间段，可单独播放')
let playbackStarts = null

function showAll() {
  shown.value = versions.value.map(side => side.file.uuid)
}

function setPlayer(id, player) {
  if (player) players.set(id, player)
  else players.delete(id)
}

function videoUrl(file) {
  const id = encodeURIComponent(file.uuid)
  return remux[file.uuid] ? `/api/transcode?uuid=${id}&mode=copy` : `/api/stream?uuid=${id}`
}

function playbackError(id) {
  if (remux[id]) failed[id] = true
  else remux[id] = true
}

function align(player, side) {
  if (!player || remux[side.file.uuid]) return
  const start = playbackStarts?.get(side.file.uuid) ?? side.start
  try { player.currentTime = start / 1000 } catch { /* 文件可能不支持跳转 */ }
}

function playTogether() {
  if (!canPlayTogether.value) return
  playbackStarts = startTimes.value
  sides.value.forEach(side => {
    const player = players.get(side.file.uuid)
    if (!player) return
    align(player, side)
    void player.play().catch(() => {})
  })
}

function pauseAll() {
  players.forEach(player => player?.pause())
}

watch(shown, () => {
  pauseAll()
  playbackStarts = null
}, { flush: 'sync' })

function recycle() {
  pauseAll()
  emit('trash', props.pairs)
}

function playerLink(side) {
  return router.resolve({ name: 'Files', query: { path: folder(side.file.path) || undefined,
    video: side.file.uuid, at: Math.floor(side.start / 1000) } }).href
}

function fileSize(bytes) {
  if (bytes >= 1024 ** 3) return `${(bytes / 1024 ** 3).toFixed(2)} GiB`
  if (bytes >= 1024 ** 2) return `${(bytes / 1024 ** 2).toFixed(1)} MiB`
  if (bytes >= 1024) return `${Math.round(bytes / 1024)} KiB`
  return `${bytes} B`
}
</script>

<style scoped>
.comparison-tools { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin-bottom: 14px; }
.comparison-tools .el-button + .el-button { margin-left: 0; }
.version-picker { min-width: 0; border: 1px solid var(--el-border-color); border-radius: 8px; margin-bottom: 12px; padding: 6px 10px; }
.version-picker legend { padding: 0 5px; }
.version-picker .el-checkbox-group { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 0 10px; }
.version-picker .el-checkbox { max-width: 100%; margin: 0; overflow: hidden; }
.version-picker :deep(.el-checkbox__label) { overflow: hidden; text-overflow: ellipsis; }
.alignment-hint { font-size: 12px; color: var(--el-text-color-secondary); }
.comparison-panes { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px; }
.comparison-panes.multi { grid-template-columns: repeat(3, minmax(0, 1fr)); }
.comparison-pane { min-width: 0; padding: 12px; border: 1px solid var(--el-border-color); border-radius: 8px; }
.comparison-pane h3, .video-path { overflow-wrap: anywhere; }
.comparison-pane h3 { color: var(--el-text-color-primary); font-size: 14px; }
.video-path, .video-details, .pane-actions { font-size: 12px; color: var(--el-text-color-secondary); }
.video-path { margin: 4px 0; }
.video-details, .pane-actions, .review-control { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; }
.pane-actions { justify-content: space-between; margin: 8px 0 12px; }
.pane-actions a { color: var(--el-color-primary); }
.review-control .el-select { width: 112px; }
.comparison-pane video, .playback-error { display: block; width: 100%; aspect-ratio: 16/9; margin-top: 10px; background: #141c25; }
.playback-error { display: grid; place-items: center; color: #e1e8ef; }
@media (max-width: 680px) {
  .comparison-panes, .comparison-panes.multi, .version-picker .el-checkbox-group { grid-template-columns: minmax(0, 1fr); }
}
</style>
