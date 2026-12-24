package main

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Optional local browser fixture. It serves the real embedded frontend and API
// against six generated copies and never opens an existing mount or database.
func TestComputeBrowserFixture(t *testing.T) {
	address := os.Getenv("PAN_COMPUTE_BROWSER_ADDR")
	if address == "" {
		t.Skip("set PAN_COMPUTE_BROWSER_ADDR for local browser verification")
	}
	store, root, _ := syntheticMatchFixture(t)
	clip := filepath.Join(t.TempDir(), "synthetic.mp4")
	command := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"testsrc2=size=320x180:rate=15", "-t", "6", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart", clip)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("synthetic clip: %v %s", err, output)
	}
	data, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		path := filepath.Join(root, id+".mp4")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := UpsertFile(&FileRecord{UUID: id, Name: id + ".mp4", FullPath: path, ParentPath: root, Ext: "mp4", Size: info.Size()}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE compute_fingerprints SET size=?,mtime=? WHERE file=?`, info.Size(), info.ModTime().UnixNano(), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.newRun(t.Context()); err != nil {
		t.Fatal(err)
	}
	job, err := store.claim(t.Context(), "cpu")
	if err != nil || job == nil || job.Kind != "match" {
		t.Fatalf("fixture matching: %+v %v", job, err)
	}
	var through int64
	if err := store.db.QueryRow("SELECT max(id) FROM compute_jobs WHERE kind='scan'").Scan(&through); err != nil {
		t.Fatal(err)
	}
	if err := store.saveMatches(t.Context(), job.ID, job.Lease, computeMatchBatch{Through: through}); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(t.Context(), job.ID, job.Lease, computeResult{}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{}, 1)
	router := InitAPI()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/__fixture/stop" && r.Method == "POST" {
			w.WriteHeader(http.StatusOK)
			select {
			case stop <- struct{}{}:
			default:
			}
			return
		}
		router.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	go server.Serve(listener)
	t.Logf("local synthetic browser fixture: http://%s/videos/similar", listener.Addr())
	select {
	case <-stop:
	case <-t.Context().Done():
		t.Fatal("browser fixture timed out")
	}
	server.Close()
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if _, err := GetFileByUUID(id); err == nil {
			t.Fatalf("browser did not recycle selected %s", id)
		}
		if err := TrashRestore(id); err != nil {
			t.Fatalf("restore browser selection %s: %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "f.mp4")); err != nil {
		t.Fatalf("browser changed unselected video: %v", err)
	}
}
