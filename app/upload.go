package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
)

type uploadResult struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Renamed bool   `json:"renamed,omitempty"`
	Skipped bool   `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Only the final rename and index update are serialized. Incoming bodies and
// the large-file merge can still use the disk concurrently.
var finishUploadMu sync.Mutex

func handleUpload(w http.ResponseWriter, r *http.Request) {
	absDir, err := sanitizePath(AppConfig.MountPath, r.URL.Query().Get("path"))
	if err != nil {
		respondError(w, http.StatusBadRequest, "非法路径")
		return
	}
	reader, err := r.MultipartReader()
	if err != nil {
		respondError(w, http.StatusBadRequest, "无效的请求格式")
		return
	}
	if err := os.MkdirAll(absDir, 0755); err != nil {
		respondError(w, http.StatusInternalServerError, "创建目标目录失败")
		return
	}

	var results []uploadResult
	saved := 0
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			respondError(w, http.StatusBadRequest, "上传内容不完整，请重试")
			return
		}
		name := part.FileName()
		if part.FormName() != "files" || name == "" {
			part.Close()
			continue
		}

		result, err := saveUploadPart(absDir, name, part)
		part.Close()
		if err != nil {
			log.Printf("[上传] 保存失败: %s, %v", name, err)
			result = uploadResult{Name: name, Error: "保存文件失败，请检查文件名、磁盘空间和写入权限"}
		} else {
			saved++
		}
		results = append(results, result)
	}

	switch {
	case len(results) == 0:
		respondError(w, http.StatusBadRequest, "没有选择文件")
	case saved == 0:
		respondError(w, http.StatusInternalServerError, results[0].Error)
	default:
		respondJSON(w, http.StatusOK, results)
	}
}

func createUploadFile(dir string) (*os.File, error) {
	// Use the same mode and umask as files created by the existing uploader.
	path := filepath.Join(dir, ".upload_"+uuid.NewString())
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
}

func saveUploadPart(dir, name string, body io.Reader) (uploadResult, error) {
	// Leave room for the final filename to use the filesystem's full limit.
	tmp, err := createUploadFile(dir)
	if err != nil {
		return uploadResult{}, err
	}
	defer os.Remove(tmp.Name())
	hash := md5.New()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hash), body)
	if err := errors.Join(copyErr, tmp.Close()); err != nil {
		return uploadResult{}, err
	}
	return finishUpload(dir, name, tmp.Name(), hex.EncodeToString(hash.Sum(nil)), written)
}

func finishUpload(dir, name, tmp, digest string, size int64) (uploadResult, error) {
	if !filepath.IsLocal(name) || name != filepath.Base(name) || name == "." {
		return uploadResult{}, fmt.Errorf("无效的文件名")
	}
	finishUploadMu.Lock()
	defer finishUploadMu.Unlock()

	result := uploadResult{Name: name, Size: size}
	exact, content := FindDuplicate(dir, name, digest, size)
	for _, duplicate := range []*FileRecord{exact, content} {
		if duplicate != nil {
			if info, err := os.Stat(duplicate.FullPath); err == nil && info.Mode().IsRegular() && info.Size() == size {
				result.Skipped = true
				log.Printf("[上传] 跳过重复: %s (已存在: %s)", name, duplicate.Name)
				return result, nil
			}
		}
	}

	target := filepath.Join(dir, name)
	if _, err := os.Lstat(target); err == nil {
		// Abort on filesystem errors so a name near the length limit never
		// causes the conflict loop to run indefinitely.
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		for index := 1; ; index++ {
			result.Name = fmt.Sprintf("%s(%d)%s", base, index, ext)
			target = filepath.Join(dir, result.Name)
			if _, err := os.Lstat(target); os.IsNotExist(err) {
				break
			} else if err != nil {
				return uploadResult{}, err
			}
		}
		result.Renamed = true
	} else if !os.IsNotExist(err) {
		return uploadResult{}, err
	}

	MarkUploading(target)
	defer ClearUploading(target)
	if err := os.Rename(tmp, target); err != nil {
		return uploadResult{}, err
	}
	err := UpsertFile(&FileRecord{
		UUID: uuid.NewString(), Name: result.Name, ParentPath: dir, FullPath: target,
		Size: size, Ext: getExt(result.Name), MD5: digest,
	})
	if err != nil {
		return uploadResult{}, errors.Join(err, os.Remove(target))
	}

	SubmitThumbnailTask(target)
	InvalidateDirSizeCache(dir)
	log.Printf("[上传] 完成: %s (%s)", result.Name, formatFileSize(size))
	return result, nil
}

// ChunkUploadMeta also supports sessions created before chunk_size and result
// were added. Those sessions are validated against the final file size.
type ChunkUploadMeta struct {
	FileName    string        `json:"file_name"`
	FileSize    int64         `json:"file_size"`
	TotalChunks int           `json:"total_chunks"`
	Path        string        `json:"path"`
	ChunkSize   int64         `json:"chunk_size,omitempty"`
	Result      *uploadResult `json:"result,omitempty"`
}

type chunkUpload struct {
	id uuid.UUID
}

var chunkUploadLocks [256]sync.RWMutex

func (upload chunkUpload) lock() *sync.RWMutex { return &chunkUploadLocks[upload.id[15]] }
func (upload chunkUpload) dir() string         { return filepath.Join(DataDir, upload.id.String()) }
func (upload chunkUpload) metaPath() string    { return upload.dir() + ".meta" }
func (upload chunkUpload) chunkPath(index int) string {
	return filepath.Join(upload.dir(), fmt.Sprintf("chunk_%d", index))
}

func (upload chunkUpload) writeMeta(meta *ChunkUploadMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(DataDir, ".upload-meta-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), upload.metaPath())
}

func (upload chunkUpload) readMeta(w http.ResponseWriter) *ChunkUploadMeta {
	data, err := os.ReadFile(upload.metaPath())
	if os.IsNotExist(err) {
		respondError(w, http.StatusNotFound, "上传任务不存在或已过期")
		return nil
	}
	var meta ChunkUploadMeta
	if err != nil || json.Unmarshal(data, &meta) != nil {
		respondError(w, http.StatusInternalServerError, "读取上传信息失败")
		return nil
	}
	return &meta
}

func readChunkUpload(w http.ResponseWriter, r *http.Request) (chunkUpload, bool) {
	id, err := uuid.Parse(mux.Vars(r)["uploadId"])
	if err != nil {
		respondError(w, http.StatusNotFound, "上传任务不存在")
	}
	return chunkUpload{id: id}, err == nil
}

func handleUploadChunkInit(w http.ResponseWriter, r *http.Request) {
	var meta ChunkUploadMeta
	if err := json.NewDecoder(r.Body).Decode(&meta); err != nil {
		respondError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if meta.FileName == "" || meta.TotalChunks <= 0 || meta.FileSize <= 0 || meta.ChunkSize < 0 ||
		(meta.ChunkSize > 0 && int64(meta.TotalChunks) != (meta.FileSize-1)/meta.ChunkSize+1) {
		respondError(w, http.StatusBadRequest, "文件大小或分片数量无效")
		return
	}
	if _, err := sanitizePath(AppConfig.MountPath, meta.Path); err != nil {
		respondError(w, http.StatusBadRequest, "非法路径")
		return
	}
	meta.Result = nil
	upload := chunkUpload{id: uuid.New()}
	if err := os.Mkdir(upload.dir(), 0755); err != nil {
		respondError(w, http.StatusInternalServerError, "创建分片目录失败")
		return
	}
	if err := upload.writeMeta(&meta); err != nil {
		os.Remove(upload.dir())
		respondError(w, http.StatusInternalServerError, "创建上传任务失败")
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"upload_id": upload.id.String()})
}

func handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	upload, ok := readChunkUpload(w, r)
	if !ok {
		return
	}
	lock := upload.lock()
	lock.RLock()
	defer lock.RUnlock()
	meta := upload.readMeta(w)
	if meta == nil {
		return
	}
	if meta.Result != nil {
		respondError(w, http.StatusConflict, "上传任务已完成")
		return
	}
	if err := r.ParseMultipartForm(0); err != nil {
		respondError(w, http.StatusBadRequest, "读取分片失败，请重试")
		return
	}
	defer r.MultipartForm.RemoveAll()

	index, err := strconv.Atoi(r.FormValue("chunk_index"))
	if err != nil || index < 0 || index >= meta.TotalChunks {
		respondError(w, http.StatusBadRequest, "分片索引无效")
		return
	}
	part, header, err := r.FormFile("chunk")
	if err != nil {
		respondError(w, http.StatusBadRequest, "缺少分片文件")
		return
	}
	defer part.Close()
	if meta.ChunkSize > 0 && header.Size != min(meta.ChunkSize, meta.FileSize-int64(index)*meta.ChunkSize) {
		respondError(w, http.StatusBadRequest, "分片大小不符，请重试")
		return
	}

	tmp, err := os.CreateTemp(upload.dir(), ".upload-*")
	if err != nil {
		respondError(w, http.StatusInternalServerError, "创建临时分片失败")
		return
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, part)
	if err := errors.Join(err, tmp.Close()); err != nil {
		respondError(w, http.StatusInternalServerError, "写入分片失败")
		return
	}
	if err := os.Rename(tmp.Name(), upload.chunkPath(index)); err != nil {
		respondError(w, http.StatusInternalServerError, "保存分片失败")
		return
	}
	now := time.Now()
	os.Chtimes(upload.metaPath(), now, now)
	respondJSON(w, http.StatusOK, map[string]any{"chunk_index": index, "received": true})
}

func handleUploadChunkComplete(w http.ResponseWriter, r *http.Request) {
	upload, ok := readChunkUpload(w, r)
	if !ok {
		return
	}
	lock := upload.lock()
	lock.Lock()
	defer lock.Unlock()
	meta := upload.readMeta(w)
	if meta == nil {
		return
	}
	if meta.Result != nil {
		respondJSON(w, http.StatusOK, meta.Result)
		return
	}

	dir, err := sanitizePath(AppConfig.MountPath, meta.Path)
	if err != nil {
		respondError(w, http.StatusBadRequest, "非法路径")
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		respondError(w, http.StatusInternalServerError, "创建目标目录失败")
		return
	}

	tmp, err := createUploadFile(dir)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "创建目标文件失败")
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	hash := md5.New()
	writer := io.MultiWriter(tmp, hash)
	var size int64
	for index := 0; index < meta.TotalChunks; index++ {
		written, err := copyChunk(writer, upload.chunkPath(index))
		if os.IsNotExist(err) {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("缺少分片 %d，请重试上传", index+1))
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, "合并分片失败")
			return
		}
		size += written
	}
	if err := tmp.Close(); err != nil {
		respondError(w, http.StatusInternalServerError, "写入目标文件失败")
		return
	}
	if size != meta.FileSize {
		respondError(w, http.StatusBadRequest, "合并后的文件大小不符，请重试上传")
		return
	}

	result, err := finishUpload(dir, filepath.Base(meta.FileName), tmp.Name(), hex.EncodeToString(hash.Sum(nil)), size)
	if err != nil {
		log.Printf("[上传] 保存合并文件失败: %s, %v", meta.FileName, err)
		respondError(w, http.StatusInternalServerError, "保存文件失败，请检查文件名、磁盘空间和写入权限")
		return
	}
	meta.Result = &result
	// Keep the result for retrying a lost completion response. Leave the
	// chunks available if recording the result fails.
	if err := upload.writeMeta(meta); err != nil {
		log.Printf("[上传] 保存完成记录失败: %v", err)
	} else if err := os.RemoveAll(upload.dir()); err != nil {
		log.Printf("[上传] 清理已完成分片失败: %v", err)
	}
	respondJSON(w, http.StatusOK, result)
}

func copyChunk(dst io.Writer, path string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	return io.Copy(dst, file)
}

func handleUploadChunkStatus(w http.ResponseWriter, r *http.Request) {
	upload, ok := readChunkUpload(w, r)
	if !ok {
		return
	}
	lock := upload.lock()
	lock.RLock()
	defer lock.RUnlock()
	meta := upload.readMeta(w)
	if meta == nil {
		return
	}
	indices := []int{}
	hashes := map[int]string{}
	received := 0
	if meta.Result != nil {
		received = meta.TotalChunks
	} else {
		verify := r.URL.Query().Get("verify") == "1"
		for index := 0; index < meta.TotalChunks; index++ {
			if r.Context().Err() != nil {
				return
			}
			path := upload.chunkPath(index)
			if _, err := os.Stat(path); err != nil {
				continue
			}
			indices = append(indices, index)
			if verify {
				hash := sha256.New()
				if _, err := copyChunk(hash, path); err != nil {
					respondError(w, http.StatusInternalServerError, "校验已上传分片失败")
					return
				}
				hashes[index] = hex.EncodeToString(hash.Sum(nil))
			}
		}
		received = len(indices)
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"upload_id": upload.id.String(), "file_name": meta.FileName,
		"file_size": meta.FileSize, "total_chunks": meta.TotalChunks, "path": meta.Path,
		"chunk_size": meta.ChunkSize, "received_chunks": received,
		"received_indices": indices, "chunk_hashes": hashes, "result": meta.Result,
	})
}

func cleanStaleChunkUploads(maxAge time.Duration) {
	entries, err := os.ReadDir(DataDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".meta")
		if !ok {
			continue
		}
		id, err := uuid.Parse(name)
		if err != nil {
			continue
		}
		upload := chunkUpload{id: id}
		lock := upload.lock()
		// Active chunk requests also keep their session from expiring.
		if !lock.TryLock() {
			continue
		}
		if info, err := os.Stat(upload.metaPath()); err == nil && time.Since(info.ModTime()) > maxAge {
			if err := os.RemoveAll(upload.dir()); err == nil {
				os.Remove(upload.metaPath())
			}
		}
		lock.Unlock()
	}
}
