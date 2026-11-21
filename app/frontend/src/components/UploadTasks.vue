<template>
  <section v-if="tasks.length" class="upload-toast" aria-label="上传任务" :class="{ collapsed: !expanded }">
    <div class="upload-toast-header">
      <button
        type="button"
        class="upload-toggle"
        :aria-label="expanded ? '收起上传任务' : '展开上传任务'"
        :aria-expanded="expanded"
        aria-controls="upload-task-list"
        @click="expandedByUser = !expanded"
      >
        <el-icon><UploadFilled /></el-icon>
        <span class="upload-heading">
          <strong>上传任务</strong>
          <span class="upload-summary" aria-live="polite">{{ summary }}</span>
        </span>
        <el-icon class="upload-chevron"><component :is="expanded ? ArrowDown : ArrowUp" /></el-icon>
      </button>
      <el-button v-if="expanded" text size="small" :disabled="!finished" @click="clearCompletedUploads">
        {{ active ? '清除已完成' : '关闭' }}
      </el-button>
    </div>
    <div v-show="expanded" id="upload-task-list" class="upload-toast-body">
      <div v-for="task in tasks" :key="task.id" class="upload-toast-item">
        <div class="upload-item-heading">
          <span class="upload-name" :title="task.name">{{ task.name }}</span>
          <span class="upload-status" :class="task.status">{{ statusText(task) }}</span>
        </div>
        <el-progress :aria-label="task.name" :percentage="task.progress" :status="task.status === 'skipped' ? 'warning' : task.status" :stroke-width="5" />
        <div v-if="task.speed && task.phase === 'uploading'" class="upload-speed">{{ task.speed }}</div>
        <div v-if="task.renamedName" class="upload-detail">保存为：{{ task.renamedName }}</div>
        <div v-if="task.error" class="upload-error">
          <span>{{ task.error }}</span>
          <el-button size="small" link type="primary" :aria-label="`重试 ${task.name}`" @click="retryUpload(task)">重试</el-button>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup>
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { ArrowDown, ArrowUp, UploadFilled } from '@element-plus/icons-vue'
import { uploader } from '../utils/uploadStore.js'

const { tasks, retryUpload, clearCompletedUploads } = uploader
const wideScreen = window.matchMedia('(min-width: 641px)')
const wide = ref(wideScreen.matches)
const expandedByUser = ref(null)
const expanded = computed(() => expandedByUser.value ?? wide.value)
function updateWidth(event) { wide.value = event.matches }
wideScreen.addEventListener('change', updateWidth)
onBeforeUnmount(() => wideScreen.removeEventListener('change', updateWidth))

watch(() => tasks.value.length, count => {
  if (!count) expandedByUser.value = null
})

const active = computed(() => tasks.value.filter(task => !task.status).length)
const finished = computed(() => tasks.value.length - active.value)
const summary = computed(() => {
  const failed = tasks.value.filter(task => task.status === 'exception').length
  if (active.value) {
    return `${active.value} 个进行中 · ${finished.value}/${tasks.value.length} 已结束${failed ? ` · ${failed} 个失败` : ''}`
  }
  if (failed) return `已结束 · ${failed}/${tasks.value.length} 个失败`
  return `${tasks.value.length} 个任务已完成`
})

const labels = {
  success: '上传成功',
  skipped: '重复跳过',
  exception: '上传失败',
  queued: '等待上传',
  preparing: '准备文件夹',
  resuming: '校验已上传分片',
  merging: '正在合并文件',
  processing: '服务器处理中',
  uploading: '上传中',
}

function statusText(task) {
  return labels[task.status || task.phase]
}
</script>

<style scoped>
.upload-toast {
  position: fixed;
  z-index: 1900;
  right: 16px;
  bottom: max(16px, env(safe-area-inset-bottom));
  width: min(420px, calc(100vw - 32px));
  overflow: hidden;
  border: 1px solid var(--el-border-color-light);
  border-radius: 12px;
  background: var(--el-bg-color);
  box-shadow: var(--el-box-shadow-light);
  color: var(--el-text-color-primary);
}
.upload-toast.collapsed {
  width: max-content;
  max-width: calc(100vw - 32px);
}
.upload-toast-header {
  display: flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
  padding-right: 10px;
}
.upload-toast.collapsed .upload-toast-header {
  padding-right: 0;
}
.upload-toggle {
  display: flex;
  align-items: center;
  flex: 1 1 auto;
  gap: 10px;
  min-height: 48px;
  padding: 7px 12px;
  text-align: left;
  color: inherit;
  font: inherit;
  background: transparent;
  border: 0;
  cursor: pointer;
}
.upload-toggle:focus-visible {
  outline: 2px solid var(--el-color-primary);
  outline-offset: -3px;
}
.upload-toggle > .el-icon:first-child { color: var(--el-color-primary); }
.upload-heading { display: grid; gap: 2px; }
.upload-heading strong { font-size: 13px; }
.upload-chevron { margin-inline-start: auto; }
.upload-summary,
.upload-detail,
.upload-speed {
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
.upload-toast-body {
  max-height: min(340px, 42vh);
  overflow-y: auto;
  overscroll-behavior: contain;
  padding: 0 14px;
  border-top: 1px solid var(--el-border-color-light);
}
.upload-toast-item { padding: 10px 0; }
.upload-toast-item + .upload-toast-item { border-top: 1px solid var(--el-border-color-lighter); }
.upload-item-heading {
  display: flex;
  align-items: baseline;
  gap: 8px;
  margin-bottom: 6px;
}
.upload-name {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 13px;
}
.upload-status {
  color: var(--el-text-color-regular);
  font-size: 12px;
  white-space: nowrap;
}
.upload-status.success { color: var(--el-color-success); }
.upload-status.skipped { color: var(--el-color-warning); }
.upload-status.exception, .upload-error { color: var(--el-color-danger); }
.upload-detail, .upload-speed, .upload-error { margin-top: 4px; }
.upload-detail, .upload-error { overflow-wrap: anywhere; }
.upload-error {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  font-size: 12px;
}
@media (max-width: 640px) {
  .upload-toast {
    right: 10px;
    bottom: max(10px, env(safe-area-inset-bottom));
    width: calc(100vw - 20px);
  }
  .upload-toast-body { max-height: min(250px, 29vh); }
}
</style>
