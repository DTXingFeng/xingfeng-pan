package main

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func uploadMultipart(t *testing.T, handler http.Handler, path, field, name, content string, fields map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range fields {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile(field, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestUploadReportsActualSave(t *testing.T) {
	mount := setupTrashTest(t)
	handler := InitAPI()

	name := strings.Repeat("x", 240) + ".txt"
	response := uploadMultipart(t, handler, "/api/upload", "files", name, "complete", nil)
	if body, err := os.ReadFile(filepath.Join(mount, name)); response.Code != http.StatusOK || err != nil || string(body) != "complete" {
		t.Fatalf("valid long filename: status %d, body %s, read error %v", response.Code, response.Body, err)
	}

	name = strings.Repeat("x", 256) + ".txt"
	response = uploadMultipart(t, handler, "/api/upload", "files", name, "failed", nil)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("failed filesystem save returned %d: %s", response.Code, response.Body)
	}
	entries, err := os.ReadDir(mount)
	if err != nil || len(entries) != 1 {
		t.Fatalf("upload left unexpected disk entries: %v, %v", entries, err)
	}
}

func TestChunkCompletionRequiresFullFileAndCanBeRetried(t *testing.T) {
	mount := setupTrashTest(t)
	handler := InitAPI()

	call := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		return response
	}
	response := call(http.MethodPost, "/api/upload/chunk", `{"file_name":"joined.txt","file_size":6,"total_chunks":2}`)
	var init struct {
		Data struct {
			ID string `json:"upload_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &init); response.Code != http.StatusOK || err != nil || init.Data.ID == "" {
		t.Fatalf("initialization: %d %s (%v)", response.Code, response.Body, err)
	}
	path := "/api/upload/chunk/" + init.Data.ID
	for index, chunk := range map[string]string{"0": "abc", "1": "de"} {
		if response := uploadMultipart(t, handler, path, "chunk", "blob", chunk, map[string]string{"chunk_index": index}); response.Code != http.StatusOK {
			t.Fatalf("chunk %s: %d %s", index, response.Code, response.Body)
		}
	}
	if response := call(http.MethodPost, path+"/complete", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("truncated file returned %d: %s", response.Code, response.Body)
	}
	if _, err := os.Stat(filepath.Join(mount, "joined.txt")); !os.IsNotExist(err) {
		t.Fatalf("truncated file appeared in final destination: %v", err)
	}
	if response := uploadMultipart(t, handler, path, "chunk", "blob", "def", map[string]string{"chunk_index": "1"}); response.Code != http.StatusOK {
		t.Fatalf("replacement chunk: %d %s", response.Code, response.Body)
	}
	first := call(http.MethodPost, path+"/complete", "")
	second := call(http.MethodPost, path+"/complete", "")
	if first.Code != http.StatusOK || second.Code != http.StatusOK || first.Body.String() != second.Body.String() {
		t.Fatalf("completion must be repeatable: %d %s / %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if body, err := os.ReadFile(filepath.Join(mount, "joined.txt")); err != nil || string(body) != "abcdef" {
		t.Fatalf("merged bytes = %q (%v)", body, err)
	}
}

func TestUploadIndexWaitsForConcurrentWrites(t *testing.T) {
	setupTrashTest(t)
	ctx := context.Background()
	first, err := DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	var timeout int
	if err := second.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("pooled SQLite connection wait time = %d ms (%v)", timeout, err)
	}
}
