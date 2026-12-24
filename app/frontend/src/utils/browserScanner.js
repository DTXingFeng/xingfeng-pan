import { ScanTuner, SampleWindow, scanProfile } from './scanTuner.js'
const api = '/api/video-library/compute/browser'

async function post(path, body, signal, lease = '') {
  const response = await fetch(api + path, {
    method: 'POST', signal,
    headers: { 'Content-Type': 'application/json', 'X-Job-Lease': lease },
    body: JSON.stringify(body),
  })
  const envelope = await response.json()
  if (!response.ok) throw new Error(envelope.message || '扫描请求失败')
  return envelope.data
}

function videoEvent(video, event, start, signal) {
  return new Promise((resolve, reject) => {
    const cleanup = () => {
      clearTimeout(timer)
      video.removeEventListener(event, success)
      video.removeEventListener('error', failure)
      signal.removeEventListener('abort', abort)
    }
    const success = () => { cleanup(); resolve() }
    const failure = () => { cleanup(); reject(new Error('浏览器无法读取或解码此视频')) }
    const abort = () => { cleanup(); reject(signal.reason) }
    const timer = setTimeout(failure, 30000)
    video.addEventListener(event, success)
    video.addEventListener('error', failure)
    signal.addEventListener('abort', abort)
    if (signal.aborted) abort()
    else start()
  })
}

function canvas(w, h) {
  const element = document.createElement('canvas')
  element.width = w
  element.height = h
  return element
}

async function scan(job, signal, call, sampled, classified) {
  const video = document.createElement('video')
  video.muted = true
  video.preload = 'auto'
  try {
    await videoEvent(video, 'loadeddata', () => {
      video.src = api + '/jobs/' + job.id + '/input?lease=' + encodeURIComponent(job.lease)
    }, signal)
    const duration = Math.round(video.duration * 1000)
    const width = video.videoWidth, height = video.videoHeight
    if (!Number.isFinite(duration) || duration < 1 || duration > 604800000 ||
        !width || !height || width > 8192 || height > 8192 || width * height > 7680 * 4320) {
      throw new Error('视频属性超出扫描范围')
    }
    const step = duration < 12000 ? Math.max(250, Math.floor(duration / 8)) :
      Math.max(2000, Math.ceil(duration / 2048000) * 1000)
    const w = height > width ? 144 : 240, h = height > width ? 224 : 136
    const tile = canvas(w, h), sheet = canvas(3*w, 2*h)
    const ctx = tile.getContext('2d', { willReadFrequently: true, alpha: false })
    const preview = sheet.getContext('2d')
    const scale = Math.min(w / width, h / height)
    const dx = Math.max(2, 2 * Math.floor(width * scale / 2))
    const dy = Math.max(2, 2 * Math.floor(height * scale / 2))
    const targets = [8,24,40,56,72,88].map(p => Math.min(duration-1, Math.floor(duration*p/100)))
    const samples = job.kind === 'preview' ? targets :
      Array.from({length: Math.ceil(duration/step)}, (_, i) => i*step)
    classified(scanProfile(job.kind, width * height, step))
    const times = Array(6).fill(-1)
    const bytes = new Uint8Array(samples.length*12)
    const view = new DataView(bytes.buffer)
    let count = 0
    for (const at of samples) {
      signal.throwIfAborted()
      if (video.currentTime !== at/1000) {
        await videoEvent(video, 'seeked', () => { video.currentTime = at/1000 }, signal)
      }
      ctx.drawImage(video, (w-dx)>>1, (h-dy)>>1, dx, dy)
      targets.forEach((target, i) => {
        if (times[i] < 0 || Math.abs(at-target) < Math.abs(times[i]-target)) {
          preview.drawImage(tile, (i%3)*w, Math.floor(i/3)*h)
          times[i] = at
        }
      })
      if (job.kind === 'preview') { sampled(); continue }
      const pixels = ctx.getImageData(0,0,w,h).data
      const hash = await call({pixels, width:w, height:h}, [pixels.buffer])
      if (hash) {
        view.setUint32(count*12, at, true)
        view.setUint32(count*12+4, hash[0], true)
        view.setUint32(count*12+8, hash[1], true)
        count++
      }
      sampled()
    }
    const result = {duration_ms:duration,width,height,times}
    for (const quality of [0.8,0.65,0.45,0.3]) {
      result.preview = sheet.toDataURL('image/jpeg',quality).split(',')[1]
      if (result.preview.length <= 174760) break
    }
    if (job.kind === 'scan') {
      result.step_ms = step
      result.fingerprint = btoa(String.fromCharCode(...bytes.subarray(0,count*12)))
    }
    return result
  } finally {
    video.removeAttribute('src')
    video.load()
  }
}

export async function runBrowserScanner(signal, limits, running) {
  const worker = new Worker('/compute/worker.js')
  const pending = new Map()
  let serial = 0
  const rejectAll = error => {
    for (const task of pending.values()) task.reject(error)
    pending.clear()
  }
  const abort = () => rejectAll(signal.reason)
  signal.addEventListener('abort', abort)
  worker.onerror = () => rejectAll(new Error('浏览器扫描线程异常'))
  worker.onmessage = ({data}) => {
    const task = pending.get(data.id)
    if (!task) return
    pending.delete(data.id)
    if (data.error) task.reject(new Error(data.error))
    else task.resolve(data.value)
  }
  const call = (message, transfer = []) => new Promise((resolve,reject) => {
    signal.throwIfAborted()
    const id = ++serial
    pending.set(id,{resolve,reject})
    worker.postMessage({...message,id}, transfer)
  })
  const tuner = new ScanTuner()
  const active = new Map()
  let profile = 'scan/small/normal'
  const samples = new SampleWindow()
  const ceiling = () => Math.min(4, Math.max(1, limits() || 1))
  function sampled(index) {
    const keys = new Set(active.values())
    keys.delete(null)
    profile = keys.size === 1 ? keys.values().next().value : 'mixed'
    const now = performance.now()
    const level = tuner.level(profile, ceiling(), now)
    const rate = samples.record(profile, level, index, active, now)
    if (rate !== null) tuner.observe(profile, level, rate, now)
  }
  async function lane(index) {
    while (!signal.aborted && running()) {
      const concurrency = tuner.level(profile, ceiling(), performance.now())
      const job = index < concurrency && await post('/claim',{executor:'cpu'},signal)
      if (!job) {
        await new Promise(resolve => setTimeout(resolve,1200))
        continue
      }
      const base = '/jobs/' + job.id
      const controller = new AbortController()
      const jobSignal = AbortSignal.any([signal,controller.signal])
      const timer = setInterval(() => post(base+'/renew',{},jobSignal,job.lease)
        .catch(error => controller.abort(error)),12000)
      try {
        let result = {}
        if (job.kind === 'match') await call({job})
        else {
          active.set(index, null)
          try { result = await scan(job,jobSignal,call,() => sampled(index),key => active.set(index,key)) }
          catch (error) { jobSignal.throwIfAborted(); result = {error:error.message} }
          finally { active.delete(index) }
        }
        await post(base+'/result',result,jobSignal,job.lease)
      } finally { clearInterval(timer) }
    }
  }
  try {
    await call({})
    await Promise.all(Array.from({length:4},(_,i)=>lane(i)))
  } finally {
    worker.terminate()
    signal.removeEventListener('abort',abort)
    rejectAll(new Error('扫描已停止'))
  }
}
