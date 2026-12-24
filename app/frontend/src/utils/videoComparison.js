export const folder = path => path.slice(0, Math.max(0, path.lastIndexOf('/')))

export function time(ms) {
  const seconds = Math.floor(ms / 1000)
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor(seconds / 60) % 60
  const pad = value => String(value).padStart(2, '0')
  return hours ? `${hours}:${pad(minutes)}:${pad(seconds % 60)}` : `${minutes}:${pad(seconds % 60)}`
}

export const reviewLabels = { pending: '待确认', keep: '保留', ignore: '忽略' }

function matchRange(pair, file) {
  return file.uuid === pair.a
    ? { start: pair.start_a, end: pair.end_a }
    : { start: pair.start_b, end: pair.end_b }
}

export function comparisonVersions(pairs) {
  if (!pairs.length) return []
  const reference = pairs[0].left
  return [
    { file: reference, ...matchRange(pairs[0], reference), reference: true },
    ...pairs.map(pair => ({
      file: pair.right,
      ...matchRange(pair, pair.right),
      referenceRange: matchRange(pair, reference),
    })),
  ]
}

// Use the first point all selected links actually share on the reference timeline.
export function comparisonStartTimes(versions) {
  if (versions.length < 2) return null
  const links = versions.filter(version => !version.reference)
  const start = Math.max(...links.map(link => link.referenceRange.start))
  const end = Math.min(...links.map(link => link.referenceRange.end))
  if (start >= end) return null

  return new Map(versions.map(version => {
    if (version.reference) return [version.file.uuid, start]
    const range = version.referenceRange
    const fraction = (start - range.start) / (range.end - range.start)
    return [version.file.uuid, version.start + fraction * (version.end - version.start)]
  }))
}
