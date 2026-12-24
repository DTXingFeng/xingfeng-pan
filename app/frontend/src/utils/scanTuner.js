export function scanProfile(kind, pixels, interval) {
  const size = pixels <= 1280 * 720 ? 'small' : pixels <= 1920 * 1080 ? 'hd' : 'large'
  const spacing = interval < 1000 ? 'dense' : interval <= 2000 ? 'normal' : 'sparse'
  return [kind, size, spacing].join('/')
}

// Each rate measures total completed samples per second across active videos.
export class ScanTuner {
  profiles = new Map()

  level(key, ceiling, now) {
    let profile = this.profiles.get(key)
    if (!profile) {
      profile = { scores: new Map(), preferred: key.includes('/hd/') ? 2 : 4 }
      this.profiles.set(key, profile)
    }
    const levels = Array.from({ length: ceiling }, (_, i) => i + 1)
    const preferred = Math.min(ceiling, profile.preferred)
    const order = [preferred, ...levels.filter(level => level !== preferred)]
    const probe = order.find(level => !profile.scores.has(level))
    if (probe) return probe
    const oldest = levels.reduce((a,b) => profile.scores.get(a).time <= profile.scores.get(b).time ? a : b)
    if (now - profile.scores.get(oldest).time > 60000) return oldest
    return order.reduce((a,b) => profile.scores.get(b).rate > profile.scores.get(a).rate ? b : a)
  }

  observe(key, level, rate, now) {
    const profile = this.profiles.get(key)
    const previous = profile.scores.get(level)
    if (previous && Math.abs(rate / previous.rate - 1) >= 0.2) {
      profile.scores.clear()
    } else if (previous) {
      rate = 0.5 * (previous.rate + rate)
    }
    profile.scores.set(level, { rate, time: now })
  }
}

export class SampleWindow {
  key = ''
  started = 0
  last = 0
  frames = 0
  participants = new Set()

  record(profile, level, index, active, now) {
    for (const lane of active.keys()) {
      if (lane >= level) {
        this.key = ''
        return null
      }
    }
    const key = profile + ':' + level
    if (key !== this.key || now - this.last > 5000) {
      this.key = key
      this.started = now
      this.frames = 0
      this.participants.clear()
    } else {
      this.frames++
    }
    this.last = now
    this.participants.add(index)
    const elapsed = now - this.started
    if (elapsed < 2000 || this.participants.size !== level) return null
    this.key = ''
    return this.frames * 1000 / elapsed
  }
}
