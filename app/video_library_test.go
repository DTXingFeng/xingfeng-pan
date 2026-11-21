package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestVideoLibraryPreservesLabelsAcrossMoveAndChecksPreviewFreshness(t *testing.T) {
	root := setupTrashTest(t)
	handler := InitAPI()

	create := func(name, ext string) string {
		t.Helper()
		id := uuid.NewString()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("video library fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := UpsertFile(&FileRecord{UUID: id, Name: name, ParentPath: root,
			FullPath: path, Ext: ext, Size: 21}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	videoID := create("first.mp4", "mp4")
	otherVideo := create("second.mkv", "mkv")
	textID := create("notes.txt", "txt")

	call := func(method, url string, input any) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(method, url, bytes.NewReader(body))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	assertSuccess := func(response *httptest.ResponseRecorder) {
		t.Helper()
		if response.Code != http.StatusOK {
			t.Fatalf("unexpected HTTP %d: %s", response.Code, response.Body)
		}
	}

	const api = "/api/video-library"
	response := call("POST", api+"/labels", map[string]any{"kind": "collection", "name": "私有素材"})
	assertSuccess(response)
	var label struct{ Data videoLabel }
	if err := json.Unmarshal(response.Body.Bytes(), &label); err != nil {
		t.Fatal(err)
	}
	assignment := func(ids ...string) *httptest.ResponseRecorder {
		return call("POST", api+"/assignments", map[string]any{"label_id": label.Data.ID, "videos": ids})
	}
	assertSuccess(assignment(videoID))
	if failed := assignment(otherVideo, textID); failed.Code != http.StatusNotFound {
		t.Fatalf("non-video selection returned %d: %s", failed.Code, failed.Body)
	}

	oldPath := filepath.Join(root, "first.mp4")
	newPath := filepath.Join(root, "moved.mp4")
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	if err := UpdateFileRename(oldPath, newPath, "moved.mp4", "mp4"); err != nil {
		t.Fatal(err)
	}
	src, err := openVideoSource(videoID, newPath)
	if err != nil {
		t.Fatal(err)
	}
	duration := int64(8300)
	if err := src.saveDetails(context.Background(), videoDetails{durationMS: &duration, width: 640, height: 360}); err != nil {
		t.Fatal(err)
	}
	list := call("GET", api+"?min_ms=8000&max_ms=10000&sort=duration", nil)
	assertSuccess(list)
	var result struct {
		Data struct{ Videos []libraryVideo }
	}
	if err := json.Unmarshal(list.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Videos) != 1 || result.Data.Videos[0].Name != "moved.mp4" ||
		len(result.Data.Videos[0].Labels) != 1 || result.Data.Videos[0].Labels[0].ID != label.Data.ID {
		t.Fatalf("unexpected list after rename: %s", list.Body)
	}
	var assigned int
	if err := DB.QueryRow("SELECT count(*) FROM video_file_labels").Scan(&assigned); err != nil || assigned != 1 {
		t.Fatalf("failed batch changed existing assignments: %d (%v)", assigned, err)
	}

	previewURL := src.previewURL()
	if err := src.savePreview(context.Background(), []int64{1000, 2000}, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	image := call("GET", previewURL, nil)
	assertSuccess(image)
	if image.Header().Get("Content-Type") != "image/jpeg" || image.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("unexpected preview headers: %v", image.Header())
	}
	AppConfig.AuthToken = "test-token"
	if unauthenticated := call("GET", previewURL, nil); unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("preview was accessible without a login: %d", unauthenticated.Code)
	}
	AppConfig.AuthToken = ""

	modified := src.info.ModTime().Add(time.Hour)
	if err := os.Chtimes(newPath, modified, modified); err != nil {
		t.Fatal(err)
	}
	if stale := call("GET", previewURL, nil); stale.Code != http.StatusNotFound {
		t.Fatalf("stale preview returned HTTP %d", stale.Code)
	}
	if err := DeleteFileRecord(newPath); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"video_previews", "video_details", "video_file_labels"} {
		var rows int
		if err := DB.QueryRow("SELECT count(*) FROM "+table+" WHERE file_uuid=?", videoID).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("%s retains deleted file: %d (%v)", table, rows, err)
		}
	}
}
