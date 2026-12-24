// Compiled from the same Go fingerprint and matching functions as pan worker.
importScripts('./wasm_exec.js')
const go = new Go()
const ready = (async () => {
  const response = await fetch('./scanner.wasm')
  if (!response.ok) throw new Error('无法加载扫描模块')
  const { instance } = await WebAssembly.instantiate(await response.arrayBuffer(), go.importObject)
  go.run(instance)
})()
self.onmessage = async ({ data }) => {
  try {
    await ready
    let value
    if (data.job) {
      const { id, cursor, lease } = data.job
      await new Promise((resolve, reject) => matchJob(location.origin + '/api/video-library/compute/browser',
        id, cursor || 0, lease, error => error ? reject(new Error(error)) : resolve()))
    } else if (data.pixels) {
      value = hashFrame(data.pixels, data.width, data.height)
    }
    postMessage({ id: data.id, value })
  } catch (error) {
    postMessage({ id: data.id, error: error.message })
  }
}
