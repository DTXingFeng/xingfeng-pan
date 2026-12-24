package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func syntheticComputeStore(t *testing.T, names ...string) (*videoComputeStore, string) {
	t.Helper()
	root := setupTrashTest(t)
	AppConfig.WorkerToken = "synthetic-compute-worker-token-123456789"
	store, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	previous := computeStore
	computeStore = store
	t.Cleanup(func() { computeStore = previous; store.db.Close() })
	for _, name := range names {
		syntheticComputeFile(t, root, name)
	}
	return store, root
}

func syntheticComputeFile(t *testing.T, root, name string) {
	t.Helper()
	path := filepath.Join(root, name+".mp4")
	if err := os.WriteFile(path, []byte("synthetic-video-"+name), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := UpsertFile(&FileRecord{UUID: name, Name: name + ".mp4", FullPath: path,
		ParentPath: root, Ext: "mp4", Size: info.Size()}); err != nil {
		t.Fatal(err)
	}
}

func syntheticMatchFixture(t *testing.T) (*videoComputeStore, string, map[string]matchedFile) {
	t.Helper()
	store, root := syntheticComputeStore(t, "a", "b", "c", "d", "e", "f")
	files := map[string]matchedFile{}
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		info, err := os.Stat(filepath.Join(root, id+".mp4"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`INSERT INTO compute_fingerprints VALUES (?,?,?,6000,2000,x'00')`,
			id, info.Size(), info.ModTime().UnixNano()); err != nil {
			t.Fatal(err)
		}
		files[id] = matchedFile{UUID: id, Path: id + ".mp4", Version: matchVersionKey(info.Size(), info.ModTime().UnixNano())}
		if id != "a" {
			if _, err := store.db.Exec(`INSERT INTO compute_matches VALUES ('a',?,'same',0,6000,0,6000,3)`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	return store, root, files
}

func postSyntheticCompute(t *testing.T, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	InitAPI().ServeHTTP(response, httptest.NewRequest("POST", computeUIPath+path, bytes.NewReader(data)))
	return response
}

func TestComputeBatchTrashValidatesAllSelectionsBeforeMoving(t *testing.T) {
	for _, invalid := range []string{"stale", "duplicate", "unrelated"} {
		t.Run(invalid, func(t *testing.T) {
			_, root, files := syntheticMatchFixture(t)
			items := []map[string]string{
				{"a": "a", "b": "b", "uuid": "b", "path": files["b"].Path, "version": files["b"].Version},
				{"a": "a", "b": "c", "uuid": "c", "path": files["c"].Path, "version": files["c"].Version},
			}
			want := http.StatusBadRequest
			switch invalid {
			case "stale":
				items[1]["version"] = "old-version"
				want = http.StatusConflict
			case "duplicate":
				items[1] = items[0]
			case "unrelated":
				items[1]["uuid"] = "f"
			}
			response := postSyntheticCompute(t, "/matches/trash-batch", map[string]any{"items": items})
			if response.Code != want {
				t.Fatalf("got %d, want %d: %s", response.Code, want, response.Body)
			}
			for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
				if _, err := os.Stat(filepath.Join(root, id+".mp4")); err != nil {
					t.Fatalf("validation moved %s: %v", id, err)
				}
			}
		})
	}
}

func TestComputeBatchTrashCanMoveReferenceAndFourVersionsTogether(t *testing.T) {
	_, root, files := syntheticMatchFixture(t)
	items := []map[string]string{}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		other := id
		if id == "a" {
			other = "b"
		}
		items = append(items, map[string]string{"a": "a", "b": other, "uuid": id, "path": files[id].Path, "version": files[id].Version})
	}
	response := postSyntheticCompute(t, "/matches/trash-batch", map[string]any{"items": items})
	if response.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", response.Code, response.Body)
	}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if _, err := GetFileByUUID(id); err == nil {
			t.Fatalf("selected %s is still active", id)
		}
		if err := TrashRestore(id); err != nil {
			t.Fatalf("restore %s: %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "f.mp4")); err != nil {
		t.Fatalf("unselected version changed: %v", err)
	}
}

func TestComputeBatchTrashReportsPartialDiskFailure(t *testing.T) {
	_, root, files := syntheticMatchFixture(t)
	blocked := filepath.Join(root, ".trash", "c_c.mp4")
	if err := os.MkdirAll(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "block"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	items := []map[string]string{}
	for _, id := range []string{"b", "c"} {
		items = append(items, map[string]string{"a": "a", "b": id, "uuid": id, "path": files[id].Path, "version": files[id].Version})
	}
	response := postSyntheticCompute(t, "/matches/trash-batch", map[string]any{"items": items})
	if response.Code != http.StatusOK {
		t.Fatalf("batch: %d %s", response.Code, response.Body)
	}
	var body struct {
		Data struct {
			Results []struct {
				UUID    string
				Success bool
				Error   string
			}
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data.Results) != 2 || !body.Data.Results[0].Success || body.Data.Results[1].Success || body.Data.Results[1].Error == "" {
		t.Fatalf("partial result hidden: %s", response.Body)
	}
	if _, err := GetFileByUUID("b"); err == nil {
		t.Fatal("successful selection still active")
	}
	if _, err := GetFileByUUID("c"); err != nil {
		t.Fatalf("failed selection lost: %v", err)
	}
}

func TestComputeIncrementalRunKeepsResultsAndComparesNewVideos(t *testing.T) {
	store, root := syntheticComputeStore(t, "a", "b")
	var submitted []computeMatch
	var submittedMu sync.Mutex
	router := InitAPI()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && filepath.Base(r.URL.Path) == "matches" {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			r.Body = io.NopCloser(bytes.NewReader(data))
			var batch computeMatchBatch
			if err := json.Unmarshal(data, &batch); err != nil {
				t.Error(err)
			}
			submittedMu.Lock()
			submitted = append(submitted, batch.Matches...)
			submittedMu.Unlock()
		}
		router.ServeHTTP(w, r)
	}))
	defer server.Close()
	worker := computerWorker{base: server.URL, token: AppConfig.WorkerToken, client: server.Client()}
	frames := []fingerprintFrame{{0, 0x123455779}, {2000, 0x4433556677}, {4000, 0xffaacccc111}}
	result := computeResult{DurationMS: 6000, Width: 640, Height: 360, StepMS: 2000, Fingerprint: encodeFingerprint(frames)}
	run := func(wantScans int) {
		t.Helper()
		if err := store.newRun(t.Context()); err != nil {
			t.Fatal(err)
		}
		scans := 0
		for {
			job, err := store.claim(t.Context(), "cpu")
			if err != nil {
				t.Fatal(err)
			}
			if job == nil {
				break
			}
			if job.Kind == "scan" {
				scans++
			} else if err := worker.matchVideos(t.Context(), *job); err != nil {
				t.Fatal(err)
			}
			if err := store.finish(t.Context(), job.ID, job.Lease, resultForJob(job, result)); err != nil {
				t.Fatal(err)
			}
		}
		if scans != wantScans {
			t.Fatalf("decoded %d videos, want %d", scans, wantScans)
		}
	}
	run(2)
	pairs, total, err := store.matchPage(t.Context(), "same", 0, 24)
	if err != nil || total != 1 || len(pairs) != 1 {
		t.Fatalf("initial pair: %+v %d %v", pairs, total, err)
	}
	if err := store.setReview(t.Context(), "a", pairs[0].Left.Version, "keep"); err != nil {
		t.Fatal(err)
	}
	// Persist both positive matches and completed comparisons across a server restart.
	if err := store.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openComputeStore(DataDir, AppConfig)
	if err != nil {
		t.Fatal(err)
	}
	store, computeStore = reopened, reopened
	t.Cleanup(func() { reopened.db.Close() })
	// Restart without changes must need neither a decoder nor a comparison job.
	if err := store.newRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	job, err := store.claim(t.Context(), "cpu")
	if err != nil || job != nil {
		t.Fatalf("unchanged corpus dispatched work: %+v %v", job, err)
	}
	pairs, total, err = store.matchPage(t.Context(), "same", 0, 24)
	if err != nil || total != 1 || len(pairs) != 1 || pairs[0].Left.Review != "keep" {
		t.Fatalf("cached result lost: %+v %d %v", pairs, total, err)
	}
	syntheticComputeFile(t, root, "c")
	submittedMu.Lock()
	submitted = nil
	submittedMu.Unlock()
	run(1)
	submittedMu.Lock()
	newMatches := append([]computeMatch(nil), submitted...)
	submittedMu.Unlock()
	if len(newMatches) != 2 {
		t.Fatalf("incremental comparison submitted %d matches, want two new-old pairs", len(newMatches))
	}
	for _, match := range newMatches {
		if match.A != "c" && match.B != "c" {
			t.Fatalf("recompared unchanged pair: %+v", match)
		}
	}
	pairs, total, err = store.matchPage(t.Context(), "same", 0, 24)
	if err != nil || total != 3 || len(pairs) != 3 {
		t.Fatalf("new-old comparisons missing: %+v %d %v", pairs, total, err)
	}
	// A changed source must invalidate only its own matches and move past the saved cursor.
	syntheticComputeFile(t, root, "b")
	if err := store.newRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	pairs, total, err = store.matchPage(t.Context(), "same", 0, 24)
	if err != nil || total != 1 || len(pairs) != 1 || pairs[0].A != "a" || pairs[0].B != "c" {
		t.Fatalf("stale matches survived: %+v %d %v", pairs, total, err)
	}
	job, err = store.claim(t.Context(), "cpu")
	if err != nil || job == nil || job.Kind != "scan" || job.File != "b" {
		t.Fatalf("changed source not queued: %+v %v", job, err)
	}
	if err := store.finish(t.Context(), job.ID, job.Lease, result); err != nil {
		t.Fatal(err)
	}
	job, err = store.claim(t.Context(), "cpu")
	if err != nil || job == nil || job.Kind != "match" {
		t.Fatalf("changed comparison not queued: %+v %v", job, err)
	}
	if err := worker.matchVideos(t.Context(), *job); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(t.Context(), job.ID, job.Lease, computeResult{}); err != nil {
		t.Fatal(err)
	}
	_, total, err = store.matchPage(t.Context(), "same", 0, 24)
	if err != nil || total != 3 {
		t.Fatal(fmt.Errorf("updated comparisons: %d %v", total, err))
	}
}

func resultForJob(job *computeJob, result computeResult) computeResult {
	if job.Kind == "match" {
		return computeResult{}
	}
	return result
}
