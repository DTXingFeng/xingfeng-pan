package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gorilla/mux"
)

func initVideoLibrary() error {
	var hasModified int
	if err := DB.QueryRow("SELECT count(*) FROM pragma_table_info('files') WHERE name='modified_ns'").Scan(&hasModified); err != nil {
		return err
	}
	if hasModified == 0 {
		if _, err := DB.Exec("ALTER TABLE files ADD COLUMN modified_ns INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	_, err := DB.Exec(`
		CREATE TABLE IF NOT EXISTS video_labels (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL CHECK (kind IN ('tag', 'collection')),
			name TEXT NOT NULL COLLATE NOCASE,
			UNIQUE (kind, name)
		);
		CREATE TABLE IF NOT EXISTS video_file_labels (
			file_uuid TEXT NOT NULL,
			label_id INTEGER NOT NULL,
			PRIMARY KEY (file_uuid, label_id)
		);
		CREATE INDEX IF NOT EXISTS idx_video_file_labels_label ON video_file_labels(label_id, file_uuid);
		CREATE TABLE IF NOT EXISTS video_details (
			file_uuid TEXT PRIMARY KEY,
			modified_ns INTEGER NOT NULL,
			size INTEGER NOT NULL,
			duration_ms INTEGER,
			width INTEGER NOT NULL DEFAULT 0,
			height INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS video_previews (
			file_uuid TEXT PRIMARY KEY,
			modified_ns INTEGER NOT NULL,
			size INTEGER NOT NULL,
			times TEXT NOT NULL,
			jpeg BLOB NOT NULL,
			generated_at INTEGER NOT NULL
		);
		CREATE TRIGGER IF NOT EXISTS video_library_file_deleted AFTER DELETE ON files BEGIN
			DELETE FROM video_file_labels WHERE file_uuid=OLD.uuid;
			DELETE FROM video_details WHERE file_uuid=OLD.uuid;
			DELETE FROM video_previews WHERE file_uuid=OLD.uuid;
		END;
		CREATE TRIGGER IF NOT EXISTS video_library_label_deleted AFTER DELETE ON video_labels BEGIN
			DELETE FROM video_file_labels WHERE label_id=OLD.id;
		END;
	`)
	return err
}

func indexedModifiedNS(rec *FileRecord) int64 {
	if rec.ModifiedNS != 0 || rec.IsDir || !videoExts[rec.Ext] {
		return rec.ModifiedNS
	}
	if info, err := os.Stat(rec.FullPath); err == nil {
		return info.ModTime().UnixNano()
	}
	return 0
}

func registerVideoLibrary(api *mux.Router) {
	library := api.PathPrefix("/video-library").Subrouter()
	library.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			next.ServeHTTP(w, r)
		})
	})
	registerComputeUI(library)
	library.HandleFunc("", handleVideoLibraryList).Methods("GET", "OPTIONS")
	library.HandleFunc("/labels", handleVideoLabels).Methods("GET", "POST", "OPTIONS")
	library.HandleFunc("/labels/{id:[0-9]+}", handleEditVideoLabel).Methods("PUT", "DELETE", "OPTIONS")
	library.HandleFunc("/assignments", handleVideoAssignments).Methods("POST", "OPTIONS")
	library.HandleFunc("/index", handleVideoIndex).Methods("GET", "POST", "DELETE", "OPTIONS")
	library.HandleFunc("/{uuid}/preview", handleMakeVideoPreview).Methods("POST", "OPTIONS")
	library.HandleFunc("/{uuid}/preview.jpg", handleReadVideoPreview).Methods("GET", "OPTIONS")
}

var activeVideoCondition = "f.status='active' AND f.is_dir=0 AND " + buildFileTypeCondition("video")

const currentVideoDetailsJoin = ` LEFT JOIN video_details d ON
	d.file_uuid=f.uuid AND d.modified_ns=f.modified_ns AND d.size=f.size `

type videoLabel struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type libraryVideo struct {
	UUID       string       `json:"uuid"`
	Name       string       `json:"name"`
	Path       string       `json:"path"`
	Size       int64        `json:"size"`
	ModifiedMS int64        `json:"modified_ms"`
	DurationMS *int64       `json:"duration_ms"`
	Width      int          `json:"width"`
	Height     int          `json:"height"`
	HasThumb   bool         `json:"has_thumbnail"`
	Labels     []videoLabel `json:"labels"`
}

func videoLibraryError(w http.ResponseWriter, err error) {
	log.Printf("[视频库] %v", err)
	respondError(w, http.StatusInternalServerError, "视频库操作失败")
}

func handleVideoLibraryList(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	page, _ := strconv.Atoi(query.Get("page"))
	if page < 1 || page > 10_000_000 {
		page = 1
	}
	const pageSize = 24
	where := []string{activeVideoCondition}
	var args []any
	if text := strings.TrimSpace(query.Get("q")); text != "" {
		where = append(where, "instr(lower(f.name), lower(?)) > 0")
		args = append(args, text)
	}
	for _, filter := range []struct{ param, expression string }{
		{"min_ms", "d.duration_ms >= ?"},
		{"max_ms", "d.duration_ms < ?"},
		{"min_size", "f.size >= ?"},
		{"max_size", "f.size < ?"},
		{"after_ms", "f.modified_ns / 1000000 >= ?"},
		{"label_id", "EXISTS (SELECT 1 FROM video_file_labels l WHERE l.file_uuid=f.uuid AND l.label_id=?)"},
	} {
		raw := query.Get(filter.param)
		if raw == "" {
			continue
		}
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value < 0 {
			respondError(w, http.StatusBadRequest, "筛选参数无效")
			return
		}
		where = append(where, filter.expression)
		args = append(args, value)
	}
	order := map[string]string{
		"recent": "f.modified_ns DESC", "name": "f.name COLLATE NOCASE",
		"size": "f.size DESC", "duration": "d.duration_ms DESC",
	}[query.Get("sort")]
	if order == "" {
		order = "f.modified_ns DESC"
	}

	from := " FROM files f " + currentVideoDetailsJoin + " WHERE " + strings.Join(where, " AND ")
	var total int64
	if err := DB.QueryRowContext(r.Context(), "SELECT count(*)"+from, args...).Scan(&total); err != nil {
		videoLibraryError(w, err)
		return
	}
	videos, err := queryLibraryVideos(r, from, order, append(args, pageSize, (page-1)*pageSize))
	if err != nil {
		videoLibraryError(w, err)
		return
	}
	if err := loadLibraryLabels(r, videos); err != nil {
		videoLibraryError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{"videos": videos, "total": total, "page": page, "page_size": pageSize})
}

func queryLibraryVideos(r *http.Request, from, order string, args []any) ([]libraryVideo, error) {
	rows, err := DB.QueryContext(r.Context(), `SELECT f.uuid, f.name, f.full_path,
		f.size, f.modified_ns / 1000000, d.duration_ms, coalesce(d.width,0), coalesce(d.height,0),
		f.has_thumbnail=1`+from+" ORDER BY "+order+", f.id LIMIT ? OFFSET ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	videos := []libraryVideo{}
	for rows.Next() {
		var video libraryVideo
		var path string
		if err := rows.Scan(&video.UUID, &video.Name, &path, &video.Size, &video.ModifiedMS, &video.DurationMS,
			&video.Width, &video.Height, &video.HasThumb); err != nil {
			return nil, err
		}
		video.Path = toRelPath(path)
		video.Labels = []videoLabel{}
		videos = append(videos, video)
	}
	return videos, rows.Err()
}

func loadLibraryLabels(r *http.Request, videos []libraryVideo) error {
	if len(videos) == 0 {
		return nil
	}
	byID := make(map[string]*libraryVideo, len(videos))
	ids := make([]any, 0, len(videos))
	for i := range videos {
		byID[videos[i].UUID] = &videos[i]
		ids = append(ids, videos[i].UUID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := DB.QueryContext(r.Context(), `
		SELECT a.file_uuid, l.id, l.kind, l.name
		FROM video_file_labels a JOIN video_labels l ON l.id=a.label_id
		WHERE a.file_uuid IN (`+placeholders+`) ORDER BY l.kind, l.name COLLATE NOCASE`, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var label videoLabel
		if err := rows.Scan(&id, &label.ID, &label.Kind, &label.Name); err != nil {
			return err
		}
		video := byID[id]
		video.Labels = append(video.Labels, label)
	}
	return rows.Err()
}

func validateLabelName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 48
}

func handleVideoLabels(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		rows, err := DB.QueryContext(r.Context(), "SELECT id,kind,name FROM video_labels ORDER BY kind,name COLLATE NOCASE")
		if err != nil {
			videoLibraryError(w, err)
			return
		}
		defer rows.Close()
		labels := []videoLabel{}
		for rows.Next() {
			var label videoLabel
			if err := rows.Scan(&label.ID, &label.Kind, &label.Name); err != nil {
				videoLibraryError(w, err)
				return
			}
			labels = append(labels, label)
		}
		if err := rows.Err(); err != nil {
			videoLibraryError(w, err)
			return
		}
		respondJSON(w, http.StatusOK, labels)
		return
	}

	var label videoLabel
	if json.NewDecoder(r.Body).Decode(&label) != nil {
		respondError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	label.Name = strings.TrimSpace(label.Name)
	if !validateLabelName(label.Name) || (label.Kind != "tag" && label.Kind != "collection") {
		respondError(w, http.StatusBadRequest, "请输入 1 至 48 字的名称")
		return
	}
	err := DB.QueryRowContext(r.Context(), `
		INSERT INTO video_labels(kind,name) VALUES(?,?)
		ON CONFLICT(kind,name) DO NOTHING RETURNING id`, label.Kind, label.Name).Scan(&label.ID)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusConflict, "同类名称已存在")
	} else if err != nil {
		videoLibraryError(w, err)
	} else {
		respondJSON(w, http.StatusOK, label)
	}
}

func handleEditVideoLabel(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	var result sql.Result
	var err error
	if r.Method == http.MethodDelete {
		result, err = DB.ExecContext(r.Context(), "DELETE FROM video_labels WHERE id=?", id)
	} else {
		var input struct{ Name string }
		if json.NewDecoder(r.Body).Decode(&input) != nil {
			respondError(w, http.StatusBadRequest, "请求格式无效")
			return
		}
		name := strings.TrimSpace(input.Name)
		if !validateLabelName(name) {
			respondError(w, http.StatusBadRequest, "请输入 1 至 48 字的名称")
			return
		}
		result, err = DB.ExecContext(r.Context(), `
			UPDATE OR IGNORE video_labels SET name=? WHERE id=?`, name, id)
	}
	if err != nil {
		videoLibraryError(w, err)
		return
	}
	if count, err := result.RowsAffected(); err != nil {
		videoLibraryError(w, err)
		return
	} else if count == 0 {
		respondError(w, http.StatusConflict, "名称已存在或项目已移除")
		return
	}
	respondJSON(w, http.StatusOK, nil)
}

func handleVideoAssignments(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Videos  []string `json:"videos"`
		LabelID int64    `json:"label_id"`
		Remove  bool     `json:"remove"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Videos) == 0 || len(input.Videos) > 200 || input.LabelID <= 0 {
		respondError(w, http.StatusBadRequest, "请选择标签或收藏夹以及视频")
		return
	}
	total, err := updateVideoAssignments(r, input.Videos, input.LabelID, input.Remove)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "标签、收藏夹或视频已移除，请刷新")
	} else if err != nil {
		videoLibraryError(w, err)
	} else {
		respondJSON(w, http.StatusOK, map[string]int64{"changed": total})
	}
}

func updateVideoAssignments(r *http.Request, ids []string, labelID int64, remove bool) (int64, error) {
	ctx := r.Context()
	tx, err := DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// Acquire the SQLite write lock before any reads. Concurrent thumbnail
	// updates could otherwise invalidate the transaction's read snapshot.
	label, err := tx.ExecContext(ctx, "UPDATE video_labels SET name=name WHERE id=?", labelID)
	if err != nil {
		return 0, err
	}
	if count, err := label.RowsAffected(); err != nil {
		return 0, err
	} else if count == 0 {
		return 0, sql.ErrNoRows
	}

	var exists int
	var total int64
	for _, id := range ids {
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM files f WHERE f.uuid=? AND "+activeVideoCondition, id).Scan(&exists); err != nil {
			return 0, err
		}
		statement := "INSERT OR IGNORE INTO video_file_labels(file_uuid,label_id) VALUES (?,?)"
		if remove {
			statement = "DELETE FROM video_file_labels WHERE file_uuid=? AND label_id=?"
		}
		result, err := tx.ExecContext(ctx, statement, id, labelID)
		if err != nil {
			return 0, fmt.Errorf("更新视频标签: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += count
	}
	return total, tx.Commit()
}
