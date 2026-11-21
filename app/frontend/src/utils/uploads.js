import { reactive, ref } from 'vue'
import { sha256 } from '@noble/hashes/sha2.js'
import { bytesToHex } from '@noble/hashes/utils.js'

const CHUNK_SIZE = 5 * 1024 * 1024
const CHUNK_THRESHOLD = 2 * 1024 ** 3
const uploadRequest = { timeout: 0, silent: true }

function formatSpeed(bytes) {
  if (bytes < 1024) return bytes.toFixed(0) + ' B/s'
  if (bytes < 1024 ** 2) return (bytes / 1024).toFixed(1) + ' KB/s'
  return (bytes / 1024 ** 2).toFixed(1) + ' MB/s'
}

function updateProgress(task, loaded, total, startedAt, transferred = loaded) {
  if (task.status) return
  if (total > 0) {
    const progress = Math.min(99, Math.round(loaded / total * 100))
    task.progress = Math.max(task.progress, progress)
    if (loaded >= total) task.phase = 'processing'
    else if (task.phase !== 'processing') task.phase = 'uploading'
  }
  const elapsed = (Date.now() - startedAt) / 1000
  if (elapsed > 0.5 && transferred > 0) task.speed = formatSpeed(transferred / elapsed)
}

function joinPath(...parts) {
  return parts.filter(Boolean).join('/')
}

function splitPath(path) {
  const slash = path.lastIndexOf('/')
  return [slash < 0 ? '' : path.slice(0, slash), path.slice(slash + 1)]
}

function chunkSessionKey(file, dirPath) {
  return 'xingfeng:upload:' + JSON.stringify([dirPath, file.name, file.size, file.lastModified])
}

function updateSession(storage, key, id) {
  try {
    if (id) storage?.setItem(key, id)
    else storage?.removeItem(key)
  } catch {
    // The retry button still has the current session when storage is unavailable.
  }
}

export async function uploadInChunks(http, entry, storage) {
  const { file, dirPath, task } = entry
  const totalChunks = Math.ceil(file.size / CHUNK_SIZE)
  const key = chunkSessionKey(file, dirPath)
  let uploadId = entry.uploadId
  if (!uploadId) {
    try { uploadId = storage?.getItem(key) } catch { /* Storage can be disabled. */ }
  }

  let hashes = {}
  if (uploadId) {
    task.phase = 'resuming'
    try {
      const { data } = await http.get(`/api/upload/chunk/${uploadId}/status`, {
        ...uploadRequest, params: { verify: 1 },
      })
      const status = data.data
      if (status.file_name !== file.name || status.file_size !== file.size ||
          status.total_chunks !== totalChunks || status.path !== dirPath ||
          (status.chunk_size && status.chunk_size !== CHUNK_SIZE)) {
        uploadId = ''
      } else if (status.result) {
        if (entry.sessionFile === file) {
          updateSession(storage, key, '')
          return status.result
        }
        uploadId = ''
      } else {
        hashes = status.chunk_hashes || {}
      }
    } catch (error) {
      if (error.response?.status !== 404) throw error
      uploadId = ''
    }
  }

  if (!uploadId) {
    updateSession(storage, key, '')
    const { data } = await http.post('/api/upload/chunk', {
      file_name: file.name, file_size: file.size, total_chunks: totalChunks,
      chunk_size: CHUNK_SIZE, path: dirPath,
    }, uploadRequest)
    uploadId = data.data?.upload_id
    if (!uploadId) throw new Error('服务器未创建上传任务，请重试')
    updateSession(storage, key, uploadId)
  }
  entry.uploadId = uploadId
  entry.sessionFile = file

  const progressByChunk = Array(totalChunks).fill(0)
  let uploaded = 0
  let verified = 0
  let startedAt = Date.now()
  let nextIndex = 0
  let failure
  const url = `/api/upload/chunk/${uploadId}`

  function recordProgress(index, bytes, reused = false) {
    const next = Math.max(bytes, progressByChunk[index])
    const added = next - progressByChunk[index]
    uploaded += added
    if (reused) verified += added
    progressByChunk[index] = next
    updateProgress(task, uploaded, file.size, startedAt, uploaded - verified)
  }

  async function uploadChunk(index) {
    const start = index * CHUNK_SIZE
    const chunk = file.slice(start, start + CHUNK_SIZE)
    if (hashes[index]) {
      const buffer = new Uint8Array(await chunk.arrayBuffer())
      if (bytesToHex(sha256(buffer)) === hashes[index]) {
        recordProgress(index, chunk.size, true)
        return
      }
    }

    if (uploaded === verified) startedAt = Date.now()
    task.phase = 'uploading'
    const form = new FormData()
    form.append('chunk_index', index)
    form.append('chunk', chunk)
    await http.post(url, form, {
      ...uploadRequest,
      onUploadProgress: event => {
        const fraction = event.loaded / (event.total || chunk.size)
        recordProgress(index, Math.round(chunk.size * Math.min(1, fraction)))
      },
    })
    recordProgress(index, chunk.size)
  }

  async function worker() {
    while (!failure && nextIndex < totalChunks) {
      try {
        await uploadChunk(nextIndex++)
      } catch (error) {
        failure ||= error
      }
    }
  }

  await Promise.all(Array.from({ length: Math.min(3, totalChunks) }, worker))
  if (failure) throw failure
  task.phase = 'merging'
  task.speed = ''
  const { data } = await http.post(url + '/complete', null, uploadRequest)
  if (data.data?.name) updateSession(storage, key, '')
  return data.data
}

function describeError(error) {
  const message = error.response?.data?.message
  if (message) return message
  if (error.code === 'ERR_NETWORK') return '网络连接中断，连接恢复后可重试'
  if (error.response?.status) return `上传请求失败（${error.response.status}）`
  return error.message || '上传失败，请重试'
}

export function createUploader(http, notify, storage) {
  const tasks = ref([])
  const revision = ref(0)
  const entries = new Map()
  const pending = []
  let nextId = 0
  let running = 0

  function createEntry(options) {
    const entry = {
      ...options,
      task: reactive({
        id: ++nextId, name: options.name, progress: 0, status: '', phase: 'queued',
        speed: '', error: '', renamedName: '',
      }),
    }
    entries.set(entry.task.id, entry)
    tasks.value.push(entry.task)
    return entry
  }

  function getFileEntry(file, name, dirPath, prepare) {
    if (file.size > CHUNK_THRESHOLD) {
      const key = chunkSessionKey(file, dirPath)
      for (const existing of entries.values()) {
        if (existing.key !== key) continue
        if (existing.task.status === 'exception') {
          existing.file = file
          return existing
        }
        return null
      }
      return createEntry({ file, name, dirPath, prepare, key })
    }
    return createEntry({ file, name, dirPath, prepare })
  }

  async function runEntry(entry) {
    const { task, file, dirPath, prepare } = entry
    try {
      if (prepare) {
        task.phase = 'preparing'
        await prepare()
      }

      let result = { name: task.name }
      if (file) {
        task.phase = 'uploading'
        if (file.size > CHUNK_THRESHOLD) {
          result = await uploadInChunks(http, entry, storage)
        } else {
          const form = new FormData()
          form.append('files', file)
          const startedAt = Date.now()
          const response = await http.post('/api/upload', form, {
            ...uploadRequest, params: { path: dirPath },
            onUploadProgress: event => updateProgress(task, event.loaded, event.total || file.size, startedAt),
          })
          result = response.data.data?.[0]
        }
      }
      if (result?.error) throw new Error(result.error)
      if (typeof result?.name !== 'string' || !result.name) {
        throw new Error('服务器未确认文件保存，请重试')
      }
      task.progress = 100
      task.status = result.skipped ? 'skipped' : 'success'
      if (result.renamed) task.renamedName = result.name
      entries.delete(task.id)
    } catch (error) {
      task.status = 'exception'
      task.error = describeError(error)
    } finally {
      task.speed = ''
    }
    return { status: task.status, renamedName: task.renamedName, name: task.name }
  }

  function drain() {
    while (pending.length && running < 2) {
      const { entry, resolve } = pending.shift()
      running++
      runEntry(entry).then(result => {
        running--
        resolve(result)
        drain()
      })
    }
  }

  async function enqueue(batch, label) {
    if (!batch.length) return
    const requests = batch.map(entry => new Promise(resolve => {
      Object.assign(entry.task, { status: '', error: '', phase: 'queued', progress: 0 })
      pending.push({ entry, resolve })
    }))
    drain()
    const results = await Promise.all(requests)
    revision.value++
    const success = results.filter(task => task.status === 'success').length
    const failed = results.filter(task => task.status === 'exception').length
    const skipped = results.filter(task => task.status === 'skipped').length
    const renamed = results.filter(task => task.renamedName)
    const summary = `${label}：${success} 个成功${skipped ? `，${skipped} 个重复跳过` : ''}${failed ? `，${failed} 个失败` : ''}`
    if (failed || skipped) notify.warning(summary)
    else notify.success(summary)
    if (renamed.length) notify.info(`已重命名 ${renamed.length} 个文件，保存名称可在上传任务中查看`)
  }

  function uploadFiles(files, dirPath) {
    return enqueue(files.map(file => getFileEntry(file, file.name, dirPath)).filter(Boolean), '上传完成')
  }

  function uploadFolderFiles(dirs, files, basePath) {
    const directories = new Map()
    function ensureDirectory(relativePath) {
      if (!relativePath) return Promise.resolve()
      const existing = directories.get(relativePath)
      if (existing) return existing

      const [parent, name] = splitPath(relativePath)
      const creation = ensureDirectory(parent).then(async () => {
        try {
          await http.post('/api/mkdir', { path: joinPath(basePath, parent), name }, uploadRequest)
        } catch (error) {
          throw new Error(`无法创建文件夹「${relativePath}」：${describeError(error)}`)
        }
      }).catch(error => {
        directories.delete(relativePath)
        throw error
      })
      directories.set(relativePath, creation)
      return creation
    }

    const entriesWithFiles = new Set()
    const batch = files.map(({ file, relativePath }) => {
      const [parent] = splitPath(relativePath)
      for (let path = parent; path; [path] = splitPath(path)) entriesWithFiles.add(path)
      return getFileEntry(file, relativePath, joinPath(basePath, parent), () => ensureDirectory(parent))
    }).filter(Boolean)
    for (const name of dirs) {
      if (!entriesWithFiles.has(name)) batch.push(createEntry({ name, prepare: () => ensureDirectory(name) }))
    }
    return enqueue(batch, '文件夹上传完成')
  }

  function retryUpload(task) {
    const entry = entries.get(task.id)
    if (entry && task.status === 'exception') return enqueue([entry], '重试完成')
  }

  function clearCompletedUploads() {
    for (const task of tasks.value) {
      if (task.status) entries.delete(task.id)
    }
    tasks.value = tasks.value.filter(task => !task.status)
  }

  return { tasks, revision, uploadFiles, uploadFolderFiles, retryUpload, clearCompletedUploads }
}

export function collectSelectedFiles(files) {
  const folders = []
  const standalone = []
  for (const file of files) {
    if (file.webkitRelativePath) folders.push({ file, relativePath: file.webkitRelativePath })
    else standalone.push(file)
  }
  return { files: folders, standalone }
}

export async function collectDroppedFiles(transfer) {
  const items = Array.from(transfer.items || []).filter(item => item.kind === 'file')
  const standalone = items.length ? [] : Array.from(transfer.files)
  const dirs = []
  const files = []
  const unreadable = new Set()

  // Capture entries before awaiting anything. The drag data store closes
  // as soon as the browser returns from the drop event handler.
  const entries = items.map(item => {
    const entry = item.webkitGetAsEntry?.()
    if (!entry) {
      const file = item.getAsFile()
      if (file) standalone.push(file)
    }
    return entry
  }).filter(Boolean)

  async function visit(entry, parent) {
    const path = joinPath(parent, entry.name)
    try {
      if (entry.isFile) {
        const file = await new Promise((resolve, reject) => entry.file(resolve, reject))
        if (parent) files.push({ file, relativePath: path })
        else standalone.push(file)
      } else if (entry.isDirectory) {
        dirs.push(path)
        const reader = entry.createReader()
        for (;;) {
          const children = await new Promise((resolve, reject) => reader.readEntries(resolve, reject))
          if (!children.length) break
          for (const child of children) await visit(child, path)
        }
      }
    } catch {
      unreadable.add(path)
    }
  }

  for (const entry of entries) await visit(entry, '')
  return { dirs: dirs.filter(path => !unreadable.has(path)), files, standalone, unreadable: [...unreadable] }
}
