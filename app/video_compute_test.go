package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSimilarityReencodedTrimmedAndUnrelated(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 18))
	base := comparisonVideo{file: "original", duration: 48000, step: 2000}
	reencoded := comparisonVideo{file: "reencoded", duration: 48000, step: 2000}
	clip := comparisonVideo{file: "clip", duration: 24000, step: 2000}
	unrelated := comparisonVideo{file: "unrelated", duration: 48000, step: 2000}
	for at := int64(0); at < base.duration; at += base.step {
		hash := rng.Uint64()
		base.frames = append(base.frames, fingerprintFrame{At: at, Hash: hash})
		reencoded.frames = append(reencoded.frames, fingerprintFrame{At: at, Hash: hash ^ 0x300000101000})
		unrelated.frames = append(unrelated.frames, fingerprintFrame{At: at, Hash: rng.Uint64()})
		if at >= 12000 && at < 36000 {
			clip.frames = append(clip.frames, fingerprintFrame{At: at - 12000, Hash: hash ^ 7})
		}
	}
	corpus := []comparisonVideo{base, reencoded, clip, unrelated}
	candidates := suggestComparisons(t.Context(), buildComparisonIndex(corpus), corpus, 0)
	if len(candidates) < 2 {
		t.Fatalf("candidate search dropped a version or clip: %v", candidates)
	}
	full, ok := compareVideoPair(base, reencoded)
	if !ok || full.Kind != "same" || full.Frames != 24 {
		t.Fatalf("resized/reencoded-like fingerprints: %+v", full)
	}
	partial, ok := compareVideoPair(clip, base)
	if !ok || partial.Kind != "overlap" || partial.A != "clip" || partial.EndA != 24000 ||
		distanceMS(partial.StartB, 12000) > 2000 || distanceMS(partial.EndB, 36000) > 2000 {
		t.Fatalf("trimmed clip alignment: %+v", partial)
	}
	if match, ok := compareVideoPair(base, unrelated); ok {
		t.Fatalf("unrelated video matched: %+v", match)
	}
	flat := make([]byte, 240*136*3)
	if _, useful := hashVideoFrame(flat, 240, 136); useful {
		t.Fatal("blank frames must not contribute votes")
	}
}

func TestComputeQueueLeasePauseResumeAndReuse(t *testing.T) {
	ctx := context.Background()
	root := setupTrashTest(t)
	AppConfig.AuthToken = "website-test-credential"
	key, err := computeToken()
	if err != nil {
		t.Fatal(err)
	}
	AppConfig.WorkerToken = key
	store, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	prior := computeStore
	computeStore = store
	t.Cleanup(func() {
		computeStore = prior
		store.db.Close()
	})

	id := uuid.NewString()
	source := filepath.Join(root, "media.mp4")
	data := bytes.Repeat([]byte("synthetic-media-bytes"), 2048)
	if err := os.WriteFile(source, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := UpsertFile(&FileRecord{UUID: id, Name: "media.mp4", FullPath: source, ParentPath: root,
		Ext: "mp4", Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}

	router := InitAPI()
	call := func(method, path, token, lease string, body any, readRange string) *httptest.ResponseRecorder {
		t.Helper()
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(buf))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if lease != "" {
			req.Header.Set("X-Job-Lease", lease)
		}
		if readRange != "" {
			req.Header.Set("Range", readRange)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	assertStatus := func(response *httptest.ResponseRecorder, want int) {
		t.Helper()
		if response.Code != want {
			t.Fatalf("HTTP response = %d, want %d: %s", response.Code, want, response.Body)
		}
	}
	assertStatus(call("POST", computeWorkerPath+"/claim", AppConfig.AuthToken, "", map[string]string{"executor": "gpu"}, ""), 401)
	assertStatus(call("GET", computeUIPath, key, "", nil, ""), 401)
	assertStatus(call("POST", computeUIPath+"/run", AppConfig.AuthToken, "", map[string]string{"action": "start"}, ""), 200)

	first, err := store.claim(ctx, "gpu")
	if err != nil || first == nil || first.Kind != "scan" {
		t.Fatalf("claim: %+v, %v", first, err)
	}
	input := computeWorkerPath + first.endpoint("input")
	assertStatus(call("GET", input, key, "wrong-lease", nil, "bytes=3-8"), 409)
	response := call("GET", input, key, first.Lease, nil, "bytes=3-8")
	assertStatus(response, 206)
	if !bytes.Equal(response.Body.Bytes(), data[3:9]) {
		t.Fatalf("ranged content = %q", response.Body)
	}
	assertStatus(call("GET", computeWorkerPath+first.endpoint("fingerprints"), key, first.Lease, nil, ""), 403)

	if err := store.setRunState(ctx, "pause"); err != nil {
		t.Fatal(err)
	}
	// Simulate a stopped computer and then a restarted server store.
	if _, err := store.db.Exec("UPDATE compute_jobs SET expires=? WHERE id=?", time.Now().Add(-time.Second).Unix(), first.ID); err != nil {
		t.Fatal(err)
	}
	store.db.Close()
	reopened, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	store, computeStore = reopened, reopened
	if next, err := store.claim(ctx, "cpu"); err != nil || next != nil {
		t.Fatalf("a paused run was dispatched: %+v, %v", next, err)
	}
	if err := store.setRunState(ctx, "resume"); err != nil {
		t.Fatal(err)
	}
	next, err := store.claim(ctx, "cpu")
	if err != nil || next == nil || next.ID != first.ID || next.Lease == first.Lease || next.Attempt != 2 {
		t.Fatalf("expired lease not replayable: %+v, %v", next, err)
	}
	assertStatus(call("GET", input, key, first.Lease, nil, "bytes=3-8"), 409)

	frames := []fingerprintFrame{{0, 0x123455779}, {2000, 0x4433556677}, {4000, 0xffaacccc111}}
	result := computeResult{DurationMS: 8000, Width: 640, Height: 360, StepMS: 2000, Fingerprint: encodeFingerprint(frames)}
	if err := store.finish(ctx, next.ID, next.Lease, result); err != nil {
		t.Fatal(err)
	}
	match, err := store.claim(ctx, "cpu")
	if err != nil || match == nil || match.Kind != "match" {
		t.Fatalf("matching was not dispatched: %+v %v", match, err)
	}
	assertStatus(call("GET", computeWorkerPath+match.endpoint("input"), key, match.Lease, nil, ""), 403)
	if err := store.saveMatches(ctx, match.ID, match.Lease, computeMatchBatch{Through: next.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.setRunState(ctx, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(ctx, match.ID, match.Lease, computeResult{}); !errors.Is(err, errComputeLease) {
		t.Fatalf("paused comparison lease was still valid: %v", err)
	}
	if err := store.setRunState(ctx, "resume"); err != nil {
		t.Fatal(err)
	}
	match, err = store.claim(ctx, "cpu")
	if err != nil || match == nil || match.Kind != "match" || match.Cursor != next.ID {
		t.Fatalf("comparison checkpoint not preserved: %+v, %v", match, err)
	}
	if err := store.finish(ctx, match.ID, match.Lease, computeResult{}); err != nil {
		t.Fatal(err)
	}
	if err := store.newRun(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := store.status(ctx)
	if err != nil || status.Total != 1 || status.Done != 1 || status.Queued != 0 {
		t.Fatalf("unchanged fingerprint not retained: %+v, %v", status, err)
	}

	var count, pageBytes int
	if err := store.db.QueryRow("PRAGMA max_page_count").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow("PRAGMA page_size").Scan(&pageBytes); err != nil || count*pageBytes != computeDBBytes {
		t.Fatal(fmt.Errorf("compute database cap %d * %d: %v", count, pageBytes, err))
	}
}

func TestComputeThousandFileCatalogWithBoundedComparison(t *testing.T) {
	root := setupTrashTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	AppConfig.AuthToken = "logic-scan-test"
	key, err := computeToken()
	if err != nil {
		t.Fatal(err)
	}
	AppConfig.WorkerToken = key
	store, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	prior := computeStore
	computeStore = store
	t.Cleanup(func() {
		computeStore = prior
		store.db.Close()
	})

	const count = 1250
	var files []*FileRecord
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("fixture-%04d.mp4", i)
		files = append(files, &FileRecord{UUID: uuid.NewString(), Name: name, FullPath: filepath.Join(root, name),
			ParentPath: root, Ext: "mp4", Size: int64(2048 + i), ModifiedNS: 1000})
	}
	if err := BatchUpsertFiles(files); err != nil {
		t.Fatal(err)
	}
	if err := store.newRun(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := store.status(ctx)
	if err != nil || status.Total != count || status.Queued != count {
		t.Fatalf("pagination dropped files: %+v, %v", status, err)
	}

	reserve := store.reserveBytes
	store.reserveBytes = ^uint64(0)
	if job, err := store.claim(ctx, "cpu"); job != nil || !errors.Is(err, errComputeSpace) {
		t.Fatalf("low free disk was not enforced: %+v, %v", job, err)
	}
	store.reserveBytes = reserve
	// Populate fingerprints without media decodes. This stresses the real
	// queue, manifest paging and matching on a four-digit catalog.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i, file := range files {
		seed := i
		if seed == 1 {
			seed = 0
		}
		rng := rand.New(rand.NewPCG(uint64(seed), 0xaa))
		var frames []fingerprintFrame
		for j := 0; j < 24; j++ {
			frames = append(frames, fingerprintFrame{At: int64(j) * 2000, Hash: rng.Uint64()})
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO compute_fingerprints VALUES (?,?,?,?,?,?)",
			file.UUID, file.Size, file.ModifiedNS, 48000, 2000, encodeFingerprint(frames)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE compute_jobs SET state='done' WHERE kind='scan'"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	job, err := store.claim(ctx, "cpu")
	if err != nil || job == nil || job.Kind != "match" {
		t.Fatalf("failed to claim matching: %+v, %v", job, err)
	}
	server := httptest.NewServer(InitAPI())
	defer server.Close()
	worker := computerWorker{base: server.URL, token: key, client: server.Client()}
	if err := worker.matchVideos(ctx, *job); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(ctx, job.ID, job.Lease, computeResult{}); err != nil {
		t.Fatal(err)
	}
	status, err = store.status(ctx)
	if err != nil || status.Compared != count || status.Matches != 1 || status.State != "done" {
		t.Fatalf("comparison outcome: %+v, %v", status, err)
	}
}

func TestComputeConcurrencyCanChangeWhileJobsRun(t *testing.T) {
	ctx := t.Context()
	setupTrashTest(t)
	key, err := computeToken()
	if err != nil {
		t.Fatal(err)
	}
	AppConfig.WorkerToken = key
	store, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	prior := computeStore
	computeStore = store
	t.Cleanup(func() {
		computeStore = prior
		store.db.Close()
	})
	if _, err := store.db.Exec(`UPDATE compute_state SET state='running';
		INSERT INTO compute_jobs(kind,file) VALUES ('scan','a'),('scan','b'),('scan','c'),('scan','d'),('scan','e')`); err != nil {
		t.Fatal(err)
	}
	router := InitAPI()
	post := func(path, token, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("%s: got %d, want %d: %s", path, response.Code, want, response.Body)
		}
		return response
	}
	post(computeUIPath+"/resources", "", `{"cpu":0,"gpu":1}`, 400)
	post(computeUIPath+"/resources", "", `{"cpu":2}`, 400)
	post(computeUIPath+"/resources", "", `{"cpu":2,"gpu":1}`, 200)
	post(computeWorkerPath+"/resources", "", `{}`, 401)
	response := post(computeWorkerPath+"/resources", key, `{"cpu_ceiling":8,"gpu_available":true,"memory_mib":4096}`, 200)
	var envelope struct{ Data computeLimits }
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || envelope.Data != (computeLimits{CPU: 2, GPU: 1}) {
		t.Fatalf("worker received wrong limits: %v %s", err, response.Body)
	}
	claim := func(executor string, want bool) *computeJob {
		t.Helper()
		job, err := store.claim(ctx, executor)
		if err != nil || (job != nil) != want {
			t.Fatalf("claim %s = %+v, err %v, want job %t", executor, job, err, want)
		}
		return job
	}
	first, second := claim("cpu", true), claim("cpu", true)
	if first.ID == second.ID || first.Lease == second.Lease {
		t.Fatalf("distinct slots received the same job: %+v %+v", first, second)
	}
	claim("cpu", false)
	gpu := claim("gpu", true)
	post(computeUIPath+"/resources", "", `{"cpu":1,"gpu":0}`, 200)
	claim("cpu", false)
	claim("gpu", false)
	for _, job := range []*computeJob{first, second, gpu} {
		if err := store.renew(ctx, job.ID, job.Lease); err != nil {
			t.Fatalf("lowering limits cancelled a running job: %v", err)
		}
	}
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openComputeStore(DataDir, AppConfig)
	if err != nil || store.limits != (computeLimits{CPU: 1, GPU: 0}) {
		t.Fatalf("limits were not persisted: %+v %v", store, err)
	}
}

func TestWorkerAdmissionRespectsAvailableResources(t *testing.T) {
	desktop := computeDesktopStatus{CPUActive: 3, GPUActive: 1, GPUAvailable: true, MemorySlots: 8}
	resources := workerResources{cpuLoad: 40, totalRAM: 16384, freeRAM: 10000, freeVRAM: 6000, decoderUse: 45}
	if cpu, gpu := resources.blocked(desktop, 2048); cpu != "" || gpu != "" {
		t.Fatalf("idle resources blocked concurrent jobs: %s %s", cpu, gpu)
	}
	resources.cpuLoad, resources.freeVRAM = 90, 2200
	if cpu, gpu := resources.blocked(desktop, 2048); cpu != "cpu_pressure" || gpu != "vram_pressure" {
		t.Fatalf("under pressure got: %s %s", cpu, gpu)
	}
	resources.freeRAM = 2200
	if cpu, gpu := resources.blocked(desktop, 2048); cpu != "memory_pressure" || gpu != "memory_pressure" {
		t.Fatalf("low RAM did not block both: %s %s", cpu, gpu)
	}
	resources.freeRAM = 10000
	desktop.MemorySlots = 4
	if cpu, gpu := resources.blocked(desktop, 2048); cpu != "memory_budget" || gpu != "memory_budget" {
		t.Fatalf("shared memory budget did not block both: %s %s", cpu, gpu)
	}
}

func TestComputeMatchTrashMovesOnlySelectedVideo(t *testing.T) {
	root := setupTrashTest(t)
	key, err := computeToken()
	if err != nil {
		t.Fatal(err)
	}
	AppConfig.WorkerToken = key
	store, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	prior := computeStore
	computeStore = store
	t.Cleanup(func() {
		computeStore = prior
		store.db.Close()
	})
	for _, name := range []string{"a", "b", "c"} {
		path := filepath.Join(root, name+".mp4")
		if err := os.WriteFile(path, []byte("synthetic-"+name), 0600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := UpsertFile(&FileRecord{UUID: name, Name: name + ".mp4", FullPath: path, ParentPath: root, Ext: "mp4", Size: info.Size()}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`INSERT INTO compute_fingerprints(file,size,mtime,duration_ms,step_ms,data)
			VALUES (?,?,?,6000,2000,x'00')`, name, info.Size(), info.ModTime().UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`INSERT INTO compute_matches(a,b,kind,start_a,end_a,start_b,end_b,frames)
		VALUES ('a','b','same',0,6000,0,6000,3),('a','c','same',0,6000,0,6000,3),('b','c','same',0,6000,0,6000,3)`); err != nil {
		t.Fatal(err)
	}
	groups, count, err := store.groupPage(t.Context(), "pending", 0, 24)
	if err != nil || count != 1 || len(groups[0].Links) != 2 || groups[0].Pending != 3 {
		t.Fatalf("expected one unreviewed group of three versions: %+v %v", groups, err)
	}
	if err := store.setReview(t.Context(), "a", "stale-version", "keep"); !errors.Is(err, errComputeConflict) {
		t.Fatalf("accepted obsolete version: %v", err)
	}
	if err := store.setReview(t.Context(), "a", groups[0].Reference.Version, "keep"); err != nil {
		t.Fatal(err)
	}
	for _, link := range groups[0].Links {
		if err := store.setReview(t.Context(), link.File.UUID, link.File.Version, "ignore"); err != nil {
			t.Fatal(err)
		}
	}
	groups, count, err = store.groupPage(t.Context(), "reviewed", 0, 24)
	if err != nil || count != 1 || groups[0].Pending != 0 || groups[0].Reference.Review != "keep" {
		t.Fatalf("expected saved marks on completed group: %+v %v", groups, err)
	}
	router := InitAPI()
	post := func(body string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", computeUIPath+"/matches/trash", bytes.NewBufferString(body))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != want {
			t.Fatalf("got %d, want %d: %s", response.Code, want, response.Body)
		}
	}
	post(`{"a":"a","b":"b"}`, 400)
	post(`{"a":"a","b":"b","uuid":"c","path":"c.mp4"}`, 400)
	post(`{"a":"a","b":"b","uuid":"a","path":"old-name.mp4"}`, 409)
	post(`{"a":"a","b":"b","uuid":"a","path":"a.mp4"}`, 200)
	post(`{"a":"a","b":"b","uuid":"b","path":"b.mp4"}`, 409)
	if _, err := GetFileByUUID("a"); err == nil {
		t.Fatal("selected file still active")
	}
	for _, id := range []string{"b", "c"} {
		if _, err := GetFileByUUID(id); err != nil {
			t.Fatalf("unselected video %s changed: %v", id, err)
		}
	}
	pairs, total, err := store.matchPage(t.Context(), "same", 0, 1)
	if err != nil || total != 1 || len(pairs) != 1 || pairs[0].A != "b" || pairs[0].B != "c" {
		t.Fatalf("candidates did not repaginate after trash: %+v, %d, %v", pairs, total, err)
	}
	if err := TrashRestore("a"); err != nil {
		t.Fatal(err)
	}
	pairs, total, err = store.matchPage(t.Context(), "same", 0, 24)
	if err != nil || total != 3 || len(pairs) != 3 {
		t.Fatalf("restored video did not return to candidates: %+v, %d, %v", pairs, total, err)
	}
	if pairs[0].Left.Review != "keep" || pairs[0].Right.Review != "ignore" {
		t.Fatalf("original versions lost their marks after restoring: %+v", pairs[0])
	}
}

func TestComputeGroupsUseDirectMatchingEvidence(t *testing.T) {
	files := map[string]matchedFile{
		"a": {UUID: "a", Review: "pending"}, "b": {UUID: "b", Review: "keep"},
		"c": {UUID: "c", Review: "pending"}, "d": {UUID: "d", Review: "pending"},
	}
	groups := groupSameMatches([]computeMatch{{A: "a", B: "b"}, {A: "b", B: "c"}, {A: "c", B: "d"}}, files)
	if len(groups) != 2 || groups[0].Reference.UUID != "b" || groups[0].Pending != 2 ||
		groups[1].Reference.UUID != "d" || len(groups[1].Links) != 1 || groups[1].Links[0].File.UUID != "c" {
		t.Fatalf("expected direct comparisons and no hidden version in a transitive chain: %+v", groups)
	}
}

func TestComputeWorksWithoutWebsiteLogin(t *testing.T) {
	root := setupTrashTest(t)
	syntheticComputeFile(t, root, "no-login-video")
	key, err := computeToken()
	if err != nil {
		t.Fatal(err)
	}
	AppConfig.AuthToken = ""
	AppConfig.WorkerToken = key
	store, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatalf("worker requires website login: %v", err)
	}
	prior := computeStore
	computeStore = store
	t.Cleanup(func() {
		computeStore = prior
		store.db.Close()
	})

	router := InitAPI()
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	status := call("GET", computeUIPath, "", "")
	var result struct{ Data computeStatus }
	if err := json.Unmarshal(status.Body.Bytes(), &result); err != nil || status.Code != 200 || !result.Data.Enabled {
		t.Fatalf("no-login status: %d %s (%v)", status.Code, status.Body, err)
	}
	if started := call("POST", computeUIPath+"/run", "", `{"action":"start"}`); started.Code != 200 {
		t.Fatalf("no-login scan start: %d %s", started.Code, started.Body)
	}

	claim := computeWorkerPath + "/claim"
	if missing := call("POST", claim, "", `{"executor":"cpu"}`); missing.Code != 401 {
		t.Fatalf("computer endpoint allowed a request without its own token: %d", missing.Code)
	}
	valid := call("POST", claim, key, `{"executor":"cpu"}`)
	var claimed struct{ Data computeJob }
	if err := json.Unmarshal(valid.Body.Bytes(), &claimed); err != nil || valid.Code != 200 || claimed.Data.Kind != "scan" {
		t.Fatalf("computer token could not claim in no-login mode: %d %s (%v)", valid.Code, valid.Body, err)
	}
}
