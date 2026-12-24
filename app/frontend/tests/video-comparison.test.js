import assert from 'node:assert/strict'
import test from 'node:test'
import { comparisonStartTimes, comparisonVersions } from '../src/utils/videoComparison.js'

const reference = { uuid: 'base' }

function match(id, referenceStart, referenceEnd, reverse = false) {
  const right = { uuid: id }
  const forward = { a: reference.uuid, b: id, start_a: referenceStart, end_a: referenceEnd, start_b: 2000, end_b: 6000 }
  return {
    ...forward,
    ...(reverse && { a: id, b: reference.uuid, start_a: 2000, end_a: 6000, start_b: referenceStart, end_b: referenceEnd }),
    left: reference,
    right,
  }
}

test('six versions keep their own matched time ranges and share a playback point', () => {
  const versions = comparisonVersions([
    match('a', 1000, 5000), match('b', 2500, 6500, true), match('c', 1500, 5500),
    match('d', 1500, 5500), match('e', 2000, 6000),
  ])
  assert.deepEqual(versions.map(side => side.file.uuid), ['base', 'a', 'b', 'c', 'd', 'e'])
  assert.deepEqual([...comparisonStartTimes(versions)], [
    ['base', 2500], ['a', 3500], ['b', 2000], ['c', 3000], ['d', 3000], ['e', 2500],
  ])
  assert.deepEqual([...comparisonStartTimes(versions.slice(1, 3))], [['a', 3500], ['b', 2000]])
})

test('versions that match disjoint sections cannot start together at a matched point', () => {
  const versions = comparisonVersions([match('a', 0, 1000), match('b', 2000, 3000)])
  assert.equal(comparisonStartTimes(versions), null)
  assert.equal(comparisonStartTimes(versions.slice(0, 1)), null)
})
