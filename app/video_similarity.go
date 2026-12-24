package main

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"net/http"
	"slices"
	"sort"
	"strconv"
)

type fingerprintFrame struct {
	At   int64
	Hash uint64
}

func encodeFingerprint(frames []fingerprintFrame) []byte {
	data := make([]byte, len(frames)*fingerprintFrameBytes)
	for i, frame := range frames {
		part := data[i*fingerprintFrameBytes:]
		binary.LittleEndian.PutUint32(part, uint32(frame.At))
		binary.LittleEndian.PutUint64(part[4:], frame.Hash)
	}
	return data
}

func decodeFingerprint(data []byte, duration int64) ([]fingerprintFrame, error) {
	if len(data) > maxFingerprintBytes || len(data)%fingerprintFrameBytes != 0 {
		return nil, errors.New("指纹大小无效")
	}
	frames := make([]fingerprintFrame, len(data)/fingerprintFrameBytes)
	last := int64(-1)
	for i := range frames {
		part := data[i*fingerprintFrameBytes:]
		at := int64(binary.LittleEndian.Uint32(part))
		if at <= last || at >= duration {
			return nil, errors.New("指纹时间戳无效")
		}
		frames[i] = fingerprintFrame{At: at, Hash: binary.LittleEndian.Uint64(part[4:])}
		last = at
	}
	return frames, nil
}

var fingerprintDCT = func() [8][16]float64 {
	var lookup [8][16]float64
	for i := range lookup {
		for j := range lookup[i] {
			lookup[i][j] = math.Cos(math.Pi * (float64(j) + .5) * float64(i) / 16)
		}
	}
	return lookup
}()

func hashVideoFrame(rgb []byte, width, height int) (uint64, bool) {
	// Average a few points inside each bin before a small separable DCT.
	// Averaging limits the influence of codec noise and tiny overlays.
	var rows [16][8]float64
	low, high := 255, 0
	for y := range rows {
		for x := 0; x < 16; x++ {
			var sum int
			for _, ty := range []int{1, 3} {
				for _, tx := range []int{1, 3} {
					i := ((4*y+ty)*height/64*width + (4*x+tx)*width/64) * 3
					sum += (77*int(rgb[i]) + 150*int(rgb[i+1]) + 29*int(rgb[i+2])) >> 8
				}
			}
			gray := sum / 4
			low, high = min(low, gray), max(high, gray)
			for column := range rows[y] {
				rows[y][column] += float64(gray) * fingerprintDCT[column][x]
			}
		}
	}
	if high-low < 20 {
		return 0, false
	}
	var signals [63]float64
	pos := 0
	for v := 0; v < 8; v++ {
		for u := 0; u < 8; u++ {
			if u == 0 && v == 0 {
				continue
			}
			for y := range rows {
				signals[pos] += rows[y][u] * fingerprintDCT[v][y]
			}
			pos++
		}
	}
	sorted := signals
	slices.Sort(sorted[:])
	var hash uint64
	for i, value := range signals {
		if value > sorted[len(sorted)/2] {
			hash |= uint64(1) << i
		}
	}
	return hash, bits.OnesCount64(hash) >= 8
}

type comparisonVideo struct {
	file     string
	cursor   int64
	duration int64
	step     int64
	frames   []fingerprintFrame
}

func (worker *computerWorker) matchVideos(ctx context.Context, job computeJob) error {
	corpus, err := worker.loadFingerprints(ctx, job)
	if err != nil {
		return err
	}
	postings := buildComparisonIndex(corpus)
	start := sort.Search(len(corpus), func(i int) bool { return corpus[i].cursor > job.Cursor })
	for start < len(corpus) {
		end := min(len(corpus), start+12)
		result := computeMatchBatch{Cursor: job.Cursor, Through: corpus[end-1].cursor}
		for index := start; index < end; index++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidates := suggestComparisons(ctx, postings, corpus, index)
			var matches []computeMatch
			for _, other := range candidates {
				if err := ctx.Err(); err != nil {
					return err
				}
				if match, ok := compareVideoPair(corpus[index], corpus[other]); ok {
					matches = append(matches, match)
				}
			}
			sort.Slice(matches, func(a, b int) bool { return rankMatch(matches[a]) > rankMatch(matches[b]) })
			result.Matches = append(result.Matches, matches[:min(len(matches), maxMatchesPerVideo)]...)
		}
		if err := worker.request(ctx, http.MethodPost, job.endpoint("matches"), job.Lease, result, nil); err != nil {
			return err
		}
		job.Cursor, start = result.Through, end
	}
	return nil
}

func (worker *computerWorker) loadFingerprints(ctx context.Context, job computeJob) ([]comparisonVideo, error) {
	var corpus []comparisonVideo
	var used int
	var after int64
	for {
		var items []videoFingerprint
		path := job.endpoint("fingerprints") + "?after=" + strconv.FormatInt(after, 10)
		if err := worker.request(ctx, http.MethodGet, path, job.Lease, nil, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return corpus, nil
		}
		for _, item := range items {
			used += len(item.Data)
			if used > maxCorpusBytes || item.Cursor <= after || item.StepMS < 250 ||
				item.StepMS > 600000 || item.DurationMS <= 0 || item.DurationMS > 7*24*60*60*1000 {
				return nil, errors.New("指纹目录超出预算或发生变化")
			}
			frames, err := decodeFingerprint(item.Data, item.DurationMS)
			if err != nil {
				return nil, err
			}
			after = item.Cursor
			corpus = append(corpus, comparisonVideo{
				file: item.File, cursor: item.Cursor, duration: item.DurationMS, step: item.StepMS, frames: frames,
			})
		}
	}
}

func representativeFrames(frames []fingerprintFrame, count int) []fingerprintFrame {
	if len(frames) <= count {
		return frames
	}
	out := make([]fingerprintFrame, count)
	for i := range out {
		out[i] = frames[(i*(len(frames)-1))/max(1, count-1)]
	}
	return out
}

func fingerprintBands(hash uint64) [8]uint32 {
	var bands [8]uint32
	for group := 0; group < 4; group++ {
		bands[group] = uint32(group)<<16 | uint32(uint16(hash>>(16*group)))
		var value uint32
		for bit := 0; bit < 16; bit++ {
			value |= uint32((hash>>uint(4*bit+group))&1) << bit
		}
		bands[4+group] = uint32(4+group)<<16 | value
	}
	return bands
}

func buildComparisonIndex(corpus []comparisonVideo) []uint64 {
	perVideo := min(96, max(1, 300000/max(1, len(corpus))))
	postings := make([]uint64, 0, perVideo*len(corpus)*8)
	for i, video := range corpus {
		for _, frame := range representativeFrames(video.frames, perVideo) {
			for _, band := range fingerprintBands(frame.Hash) {
				postings = append(postings, uint64(band)<<32|uint64(i))
			}
		}
	}
	slices.Sort(postings)
	return slices.Compact(postings)
}

func suggestComparisons(ctx context.Context, postings []uint64, corpus []comparisonVideo, index int) []int {
	votes := make([]int, len(corpus))
	seen := make([]int, len(corpus))
	for i, frame := range corpus[index].frames {
		if ctx.Err() != nil {
			return nil
		}
		for _, band := range fingerprintBands(frame.Hash) {
			key := uint64(band) << 32
			from := sort.Search(len(postings), func(i int) bool { return postings[i] >= key })
			to := sort.Search(len(postings), func(i int) bool { return postings[i] >= key+(1<<32) })
			// Ignore very common bands. Each source frame can give one
			// vote per candidate even if several bands agree.
			if to-from > max(192, len(corpus)/2) {
				continue
			}
			for _, hit := range postings[from:to] {
				other := int(uint32(hit))
				if other != index && seen[other] != i+1 {
					seen[other] = i + 1
					votes[other]++
				}
			}
		}
	}
	var candidates []int
	for i, count := range votes {
		if count >= 3 {
			candidates = append(candidates, i)
		}
	}
	sort.Slice(candidates, func(a, b int) bool {
		i, j := candidates[a], candidates[b]
		if votes[i] == votes[j] {
			return i < j
		}
		return votes[i] > votes[j]
	})
	return candidates[:min(24, len(candidates))]
}

func distanceMS(a, b int64) int64 {
	return max(a-b, b-a)
}

func rankMatch(m computeMatch) int {
	rank := m.Frames
	switch m.Kind {
	case "same":
		rank += 2 * maxFingerprintFrames
	case "overlap":
		rank += maxFingerprintFrames
	}
	return rank
}

func compareVideoPair(a, b comparisonVideo) (computeMatch, bool) {
	if a.duration > b.duration || (a.duration == b.duration && a.file > b.file) {
		a, b = b, a
	}
	if len(a.frames) < 3 || len(b.frames) < 3 {
		return computeMatch{}, false
	}
	period := max(a.step, b.step) // includes clips indexed at different cadences
	anchors := representativeFrames(a.frames, 42)
	offsets := map[int64]int{}
	scene := newSceneEvidence()
	for _, x := range anchors {
		for _, y := range b.frames {
			d := bits.OnesCount64(x.Hash ^ y.Hash)
			if d <= 9 {
				bucket := int64(math.Round(float64(y.At-x.At) / float64(period)))
				offsets[bucket]++
			}
			if d <= 6 {
				scene.record(x, y)
			}
		}
	}
	type offsetVote struct {
		offset int64
		votes  int
	}
	bins := make([]offsetVote, 0, len(offsets))
	for offset, votes := range offsets {
		if votes >= 3 {
			bins = append(bins, offsetVote{offset, votes})
		}
	}
	sort.Slice(bins, func(i, j int) bool {
		if bins[i].votes == bins[j].votes {
			left, right := distanceMS(bins[i].offset, 0), distanceMS(bins[j].offset, 0)
			if left == right {
				return bins[i].offset < bins[j].offset
			}
			return left < right
		}
		return bins[i].votes > bins[j].votes
	})
	var best computeMatch
	for _, bin := range bins[:min(len(bins), 6)] {
		result, ok := alignFrames(a, b, bin.offset*period, period)
		if ok && rankMatch(result) > rankMatch(best) {
			best = result
		}
	}
	if best.Frames == 0 && len(scene.hashes) >= 4 {
		best = matchRanges(a, b, "scene", scene.startA, scene.endA, scene.startB, scene.endB, len(scene.hashes))
	}
	if best.Frames == 0 {
		return computeMatch{}, false
	}
	if best.A > best.B {
		best.A, best.B = best.B, best.A
		best.StartA, best.StartB = best.StartB, best.StartA
		best.EndA, best.EndB = best.EndB, best.EndA
	}
	return best, true
}

type sceneEvidence struct {
	hashes                     []uint64
	startA, endA, startB, endB int64
}

func newSceneEvidence() sceneEvidence {
	return sceneEvidence{startA: math.MaxInt64, startB: math.MaxInt64}
}

func (s *sceneEvidence) record(a, b fingerprintFrame) {
	if len(s.hashes) == 8 {
		return
	}
	for _, hash := range s.hashes {
		if bits.OnesCount64(hash^a.Hash) < 8 {
			return
		}
	}
	s.hashes = append(s.hashes, a.Hash)
	s.startA, s.endA = min(s.startA, a.At), max(s.endA, a.At)
	s.startB, s.endB = min(s.startB, b.At), max(s.endB, b.At)
}

func alignFrames(a, b comparisonVideo, offset, period int64) (computeMatch, bool) {
	var best computeMatch
	tolerance := period/2 + min(int64(250), period/2)
	firstA, firstB, lastA, lastB := int64(0), int64(0), int64(-1), int64(-1)
	count := 0
	unique := newSceneEvidence()
	flush := func() {
		if count >= 3 && len(unique.hashes) >= 2 &&
			lastA-firstA >= min(2*period, a.duration/2) &&
			int64(count)*period*100 >= 60*(lastA-firstA+period) {
			match := matchRanges(a, b, "overlap", firstA, lastA, firstB, lastB, count)
			if (match.EndA-match.StartA)*100 >= a.duration*85 &&
				(match.EndB-match.StartB)*100 >= b.duration*85 {
				match.Kind = "same"
			}
			if rankMatch(match) > rankMatch(best) {
				best = match
			}
		}
		count, unique = 0, newSceneEvidence()
	}
	for _, frame := range a.frames {
		expected := frame.At + offset
		start := sort.Search(len(b.frames), func(i int) bool { return b.frames[i].At >= expected-tolerance && b.frames[i].At > lastB })
		index, bestDistance := -1, 10
		for i := start; i < len(b.frames) && b.frames[i].At <= expected+tolerance; i++ {
			distance := bits.OnesCount64(frame.Hash ^ b.frames[i].Hash)
			if distance < bestDistance {
				index, bestDistance = i, distance
			}
		}
		if index < 0 {
			continue
		}
		other := b.frames[index]
		if count > 0 && (frame.At-lastA > 3*period || other.At-lastB > 3*period) {
			flush()
		}
		if count == 0 {
			firstA, firstB = frame.At, other.At
		}
		lastA, lastB = frame.At, other.At
		count++
		unique.record(frame, other)
	}
	flush()
	return best, best.Frames > 0
}

func matchRanges(a, b comparisonVideo, kind string, firstA, lastA, firstB, lastB int64, count int) computeMatch {
	return computeMatch{
		A: a.file, B: b.file, Kind: kind,
		StartA: max(0, firstA-a.step/2), EndA: min(a.duration, lastA+a.step),
		StartB: max(0, firstB-b.step/2), EndB: min(b.duration, lastB+b.step),
		Frames: count,
	}
}
