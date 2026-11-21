import assert from 'node:assert/strict'
import test from 'node:test'
import { createHash } from 'node:crypto'
import { effect, reactive, stop } from 'vue'
import { collectDroppedFiles, createUploader, uploadInChunks } from '../src/utils/uploads.js'

function harness() {
  const requests = []
  const directories = []
  const messages = []
  const http = {
    post(url, body, config) {
      if (url === '/api/mkdir') {
        directories.push(body)
        return Promise.resolve({ data: { data: {} } })
      }
      if (url === '/api/upload/chunk') {
        return Promise.resolve({ data: { data: { upload_id: 'test-upload' } } })
      }
      return new Promise((resolve, reject) => requests.push({ url, body, config, resolve, reject }))
    },
  }
  const notify = Object.fromEntries(['success', 'warning', 'info', 'error'].map(level =>
    [level, message => messages.push({ level, message })],
  ))
  const uploader = createUploader(http, notify)
  let rendered
  const render = effect(() => { rendered = uploader.tasks.value.map(task => ({ ...task })) })
  return {
    ...uploader, http, requests, directories, messages,
    rendered: () => rendered,
    dispose: () => stop(render),
  }
}

async function until(predicate) {
  for (let i = 0; i < 100; i++) {
    if (predicate()) return
    await Promise.resolve()
  }
  assert.fail('Expected upload request was not started')
}

function file(name = 'example.txt') {
  return new File(['example contents'], name)
}

for (const kind of ['regular', 'folder']) {
  function start(h) {
    const input = file()
    return kind === 'regular'
      ? h.uploadFiles([input], '')
      : h.uploadFolderFiles(['folder'], [{ file: input, relativePath: `folder/${input.name}` }], '')
  }

  test(`${kind}: intermediate progress and final status reach the render effect`, async () => {
    const h = harness()
    try {
      const uploading = start(h)
      await until(() => h.requests.length === 1)
      h.requests[0].config.onUploadProgress({ loaded: 25, total: 100 })
      assert.equal(h.rendered()[0].progress, 25, 'UI must react to intermediate upload progress')
      h.requests[0].resolve({ data: { data: [{ name: 'example.txt' }] } })
      await uploading
      assert.equal(h.rendered()[0].status, 'success')
    } finally {
      h.dispose()
    }
  })

  test(`${kind}: completed uploads remain visible after scheduled callbacks`, async () => {
    const h = harness()
    try {
      const uploading = start(h)
      await until(() => h.requests.length === 1)
      h.requests[0].resolve({ data: { data: [{ name: 'example.txt' }] } })
      await uploading
      await new Promise(resolve => setImmediate(resolve))
      assert.equal(h.tasks.value.length, 1, 'Completed upload must remain until manually cleared')
      assert.equal(h.rendered()[0].status, 'success')
    } finally {
      h.dispose()
    }
  })
}

test('chunked: progress includes bytes sent within concurrent chunks', async () => {
  const h = harness()
  try {
    const task = reactive({ progress: 0, status: '', speed: '' })
    const chunkSize = 5 * 1024 * 1024
    const input = { name: 'big.bin', size: chunkSize * 2 + 1024, slice: (start, end) => new Blob([new Uint8Array(end - start)]) }
    const uploading = uploadInChunks(h.http, { file: input, dirPath: '', task })
    await until(() => h.requests.length === 3)
    assert.equal(typeof h.requests[0].config.onUploadProgress, 'function', 'Each chunk needs byte-level progress')
    h.requests[0].config.onUploadProgress({ loaded: 50, total: 100 })
    assert.ok(task.progress > 0 && task.progress < 100)
    const firstProgress = task.progress
    assert.equal(firstProgress, Math.round(chunkSize / 2 / input.size * 100))
    h.requests[1].config.onUploadProgress({ loaded: 50, total: 100 })
    assert.ok(task.progress > firstProgress, 'Concurrent chunks must contribute to total progress')
    assert.equal(task.progress, Math.round(chunkSize / input.size * 100))
    for (const request of h.requests.slice(0, 3)) request.resolve({ data: { data: {} } })
    await until(() => h.requests.length === 4)
    assert.ok(task.progress < 100, '100% must wait for server confirmation')
    assert.equal(task.phase, 'merging')
    h.requests[3].resolve({ data: { data: { name: input.name } } })
    await uploading
  } finally {
    h.dispose()
  }
})

test('regular: 100% waits for server confirmation and progress never moves backwards', async () => {
  const h = harness()
  try {
    const uploading = h.uploadFiles([file()], '')
    const request = h.requests[0]
    request.config.onUploadProgress({ loaded: 60, total: 100 })
    request.config.onUploadProgress({ loaded: 20, total: 100 })
    assert.equal(h.rendered()[0].progress, 60)
    request.config.onUploadProgress({ loaded: 100, total: 100 })
    assert.equal(h.rendered()[0].progress, 99)
    assert.equal(h.rendered()[0].phase, 'processing')
    assert.equal(h.rendered()[0].status, '')
    request.resolve({ data: { data: [{ name: 'example.txt' }] } })
    await uploading
    assert.equal(h.rendered()[0].progress, 100)
    assert.equal(h.rendered()[0].speed, '')
  } finally {
    h.dispose()
  }
})

test('queue: manual cleanup keeps active/queued tasks and captures the chosen directory', async () => {
  const h = harness()
  try {
    const uploading = h.uploadFiles([file(), file(), file()], 'target')
    assert.equal(h.requests.length, 2)
    assert.equal(h.rendered().length, 3)
    assert.equal(h.rendered()[2].phase, 'queued')
    assert.equal(new Set(h.rendered().map(task => task.id)).size, 3, 'Same-name tasks need unique keys')
    h.requests[0].resolve({ data: { data: [{ name: 'example.txt' }] } })
    await until(() => h.requests.length === 3)
    h.clearCompletedUploads()
    assert.equal(h.tasks.value.length, 2)
    assert.ok(h.rendered().every(task => !task.status))
    assert.ok(h.requests.every(request => request.config.params.path === 'target'))
    h.requests[1].resolve({ data: { data: [{ name: 'example.txt' }] } })
    h.requests[2].resolve({ data: { data: [{ name: 'example.txt' }] } })
    await uploading
    assert.equal(h.rendered().length, 2)
    h.clearCompletedUploads()
    assert.equal(h.rendered().length, 0)
  } finally {
    h.dispose()
  }
})

test('folder: skipped, failed and renamed results remain visible with an accurate summary', async () => {
  const h = harness()
  try {
    const inputs = ['duplicate.txt', 'failed.txt', 'renamed.txt'].map(name => ({ file: file(name), relativePath: `folder/${name}` }))
    const uploading = h.uploadFolderFiles(['folder'], inputs, '')
    await until(() => h.requests.length === 2)
    h.requests[0].resolve({ data: { data: [{ skipped: true, name: 'duplicate.txt' }] } })
    h.requests[1].reject(new Error('Disk full'))
    await until(() => h.requests.length === 3)
    h.requests[2].resolve({ data: { data: [{ renamed: true, name: 'renamed_1.txt' }] } })
    await uploading
    await new Promise(resolve => setImmediate(resolve))
    assert.deepEqual(h.rendered().map(task => task.status), ['skipped', 'exception', 'success'])
    assert.equal(h.rendered()[0].progress, 100)
    assert.equal(h.rendered()[1].error, 'Disk full')
    assert.equal(h.rendered()[2].renamedName, 'renamed_1.txt')
    assert.ok(h.messages.some(message => message.level === 'warning' && message.message.includes('1 个成功，1 个重复跳过，1 个失败')))
    h.requests[1].config.onUploadProgress({ loaded: 100, total: 100 })
    assert.equal(h.rendered()[1].progress, 0, 'Late callbacks cannot change a failed task')
  } finally {
    h.dispose()
  }
})

test('overlapping batches: finishing a batch preserves other active tasks', async () => {
  const h = harness()
  try {
    const first = h.uploadFiles([file('first.txt')], '')
    const second = h.uploadFiles([file('second.txt')], '')
    h.requests[0].resolve({ data: { data: [{ name: 'example.txt' }] } })
    await first
    await new Promise(resolve => setImmediate(resolve))
    assert.equal(h.rendered().length, 2)
    assert.equal(h.rendered()[1].status, '')
    h.requests[1].config.onUploadProgress({ loaded: 40, total: 100 })
    assert.equal(h.rendered()[1].progress, 40)
    h.requests[1].resolve({ data: { data: [{ name: 'example.txt' }] } })
    await second
  } finally {
    h.dispose()
  }
})

test('regular: missing receipt shows a retryable failure instead of success', async () => {
  const h = harness()
  try {
    const first = h.uploadFiles([file()], 'target')
    h.requests[0].resolve({ data: { data: null } })
    await first
    assert.equal(h.rendered()[0].status, 'exception')
    assert.match(h.rendered()[0].error, /未确认/)
    const retry = h.retryUpload(h.tasks.value[0])
    assert.equal(h.requests[1].config.params.path, 'target')
    h.requests[1].resolve({ data: { data: [{ name: 'example.txt' }] } })
    await retry
    assert.equal(h.rendered().length, 1)
    assert.equal(h.rendered()[0].status, 'success')
  } finally {
    h.dispose()
  }
})

test('folder: creates each directory under its actual parent and keeps empty directories', async () => {
  const h = harness()
  try {
    const uploading = h.uploadFolderFiles(['root/empty'], [
      { file: file(), relativePath: 'root/inner/example.txt' },
      { file: file('other.txt'), relativePath: 'root/inner/other.txt' },
    ], 'target')
    await until(() => h.requests.length === 2)
    assert.deepEqual(h.directories, [
      { path: 'target', name: 'root' },
      { path: 'target/root', name: 'inner' },
    ])
    assert.ok(h.requests.every(request => request.config.params.path === 'target/root/inner'))
    h.requests[0].resolve({ data: { data: [{ name: 'example.txt' }] } })
    h.requests[1].resolve({ data: { data: [{ name: 'other.txt' }] } })
    await uploading
    assert.deepEqual(h.directories[2], { path: 'target/root', name: 'empty' })
  } finally {
    h.dispose()
  }
})

test('drop: reads all batches in a directory and preserves relative paths', async () => {
  const fileEntry = name => ({ name, isFile: true, file: resolve => resolve(file(name)) })
  const directory = (name, batches) => ({
    name, isDirectory: true,
    createReader: () => ({ readEntries: resolve => resolve(batches.shift() || []) }),
  })
  const folder = directory('photos', [[fileEntry('first.txt')], [directory('more', [[fileEntry('next.txt')]])]])
  const result = await collectDroppedFiles({
    items: [{ kind: 'file', webkitGetAsEntry: () => folder }],
  })
  assert.deepEqual(result.dirs, ['photos', 'photos/more'])
  assert.deepEqual(result.files.map(entry => entry.relativePath), ['photos/first.txt', 'photos/more/next.txt'])
  assert.deepEqual(result.unreadable, [])
})

test('chunked: reuses matching server bytes and replaces a changed chunk', async () => {
  const chunkSize = 5 * 1024 * 1024
  const first = new Uint8Array(chunkSize)
  const second = new Uint8Array([1, 2, 3])
  const input = new File([first, second], 'resumed.bin')
  const storage = { getItem: () => 'previous-upload', removeItem() {} }
  const sent = []
  const hashes = {
    0: createHash('sha256').update(first).digest('hex'),
    1: createHash('sha256').update('other bytes').digest('hex'),
  }
  const http = {
    async get(path, config) {
      assert.equal(path, '/api/upload/chunk/previous-upload/status')
      assert.equal(config.params.verify, 1)
      return { data: { data: { file_name: input.name, file_size: input.size, path: '', total_chunks: 2, chunk_hashes: hashes } } }
    },
    async post(path, body) {
      if (path.endsWith('/complete')) return { data: { data: { name: input.name } } }
      assert.equal(path, '/api/upload/chunk/previous-upload')
      sent.push(body.get('chunk_index'))
      assert.equal(body.get('chunk').size, 3)
    },
  }
  const task = reactive({ progress: 0, status: '', speed: '' })
  await uploadInChunks(http, { file: input, dirPath: '', task }, storage)
  assert.deepEqual(sent, ['1'])
})
