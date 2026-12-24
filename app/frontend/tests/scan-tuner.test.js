import test from 'node:test'
import assert from 'node:assert/strict'
import { ScanTuner, SampleWindow, scanProfile } from '../src/utils/scanTuner.js'

test('learns different throughput peaks and revisits levels after a load change', () => {
  const tuner = new ScanTuner()
  const small = scanProfile('scan', 640*360, 2000)
  const hd = scanProfile('scan', 1920*1080, 2000)
  function train(key, rates, start) {
    for (let i = 0; i < 4; i++) {
      const level = tuner.level(key, 4, start+i)
      tuner.observe(key, level, rates[level-1], start+i)
    }
  }
  train(small, [27, 33, 31, 35], 0)
  train(hd, [8, 9, 8.4, 8.6], 4)
  assert.equal(tuner.level(small, 4, 10), 4)
  assert.equal(tuner.level(hd, 4, 10), 2)
  tuner.observe(small, 4, 12, 11)
  train(small, [20, 24, 15, 12], 12)
  assert.equal(tuner.level(small, 4, 20), 2)
  assert.equal(tuner.level(small, 1, 20), 1)
})

test('short jobs share a measurement window across lane handoffs', () => {
  const samples = new SampleWindow()
  for (let i = 0; i <= 8; i++) {
    const lane = i % 2
    const active = new Map([[lane, 'hd'], [1-lane, null]])
    const rate = samples.record('hd', 2, lane, active, i * 250)
    assert.equal(rate, i === 8 ? 4 : null)
  }
})

test('a draining lane and an idle gap invalidate earlier samples', () => {
  const samples = new SampleWindow()
  const active = new Map([[0, 'hd']])
  const record = ms => samples.record('hd', 1, 0, active, ms)
  assert.equal(record(0), null)
  active.set(1, 'hd')
  assert.equal(record(2000), null)
  active.delete(1)
  assert.equal(record(2100), null)
  assert.equal(record(8000), null)
  assert.equal(record(10000), 0.5)
})
