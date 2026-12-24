package main

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed video_compute.sql
var computeSchema string

var computeStore *videoComputeStore

var (
	errComputeConflict = errors.New("任务状态已变化，请刷新")
	errComputeLease    = errors.New("任务租约已过期")
	errComputeSpace    = errors.New("服务器磁盘余量不足，释放空间后会继续领取")
	errComputeQuota    = errors.New("视频指纹索引达到存储配额")
)

type videoComputeStore struct {
	db           *sql.DB
	dir          string
	token        string
	reserveBytes uint64

	mu          sync.Mutex
	lastCPU     time.Time
	lastGPU     time.Time
	limits      computeLimits
	desktop     computeDesktopStatus
	desktopSeen time.Time
}

func openComputeStore(dir string, config *Config) (*videoComputeStore, error) {
	if len(config.WorkerToken) < 32 || config.WorkerToken == config.AuthToken {
		return nil, errors.New("电脑任务令牌至少需要 32 个字符，且须不同于站点令牌")
	}
	path, err := filepath.Abs(filepath.Join(dir, "video-compute.db"))
	if err != nil {
		return nil, err
	}
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	const pageBytes = 4096
	query := url.Values{"_pragma": {
		fmt.Sprintf("max_page_count(%d)", computeDBBytes/pageBytes),
		"cache_size(-8192)", "temp_store(MEMORY)", "page_size(4096)",
	}}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := initComputeDB(db); err != nil {
		db.Close()
		return nil, err
	}
	limits := computeLimits{CPU: 8, GPU: 4}
	if err := db.QueryRow("SELECT cpu_slots,gpu_slots FROM compute_resources WHERE id=1").Scan(&limits.CPU, &limits.GPU); err != nil && !errors.Is(err, sql.ErrNoRows) {
		db.Close()
		return nil, err
	}
	reserveMiB := config.WorkerReserveMiB
	if reserveMiB <= 0 {
		reserveMiB = 1024
	}
	return &videoComputeStore{
		db: db, dir: dir, token: config.WorkerToken,
		reserveBytes: uint64(min(max(reserveMiB, 256), 65536)) * computeMiB,
		limits:       limits,
	}, nil
}

func initComputeDB(db *sql.DB) error {
	// Keep the page budget on the sole connection. DELETE journaling avoids
	// an independently growing WAL. Transaction batches are kept small on writes.
	if _, err := db.Exec("PRAGMA journal_mode=DELETE; PRAGMA cache_size=-8192; PRAGMA temp_store=MEMORY"); err != nil {
		return err
	}
	var pageSize int
	if err := db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	if pageSize != 4096 {
		return errors.New("视频索引数据库页大小无效")
	}
	var allocatedLimit int
	if err := db.QueryRow(fmt.Sprintf("PRAGMA max_page_count=%d", computeDBBytes/pageSize)).Scan(&allocatedLimit); err != nil {
		return err
	}
	if allocatedLimit*pageSize > computeDBBytes {
		return errComputeQuota
	}
	_, err := db.Exec(computeSchema)
	return err
}

func (s *videoComputeStore) checkSpace() error {
	info, err := getDiskUsage(s.dir)
	if err != nil {
		return err
	}
	if info.total < info.used || info.total-info.used < s.reserveBytes {
		return errComputeSpace
	}
	return nil
}

type computeStatus struct {
	Enabled    bool                  `json:"enabled"`
	State      string                `json:"state"`
	Phase      string                `json:"phase"`
	CPU        bool                  `json:"cpu_online"`
	GPU        bool                  `json:"gpu_online"`
	Total      int                   `json:"total"`
	Queued     int                   `json:"queued"`
	Working    int                   `json:"working"`
	Done       int                   `json:"done"`
	Cached     int                   `json:"cached"`
	Failed     int                   `json:"failed"`
	Compared   int                   `json:"compared"`
	Matches    int                   `json:"matches"`
	ScanError  string                `json:"scan_error,omitempty"`
	DiskPaused bool                  `json:"disk_paused"`
	Limits     computeLimits         `json:"limits"`
	Desktop    *computeDesktopStatus `json:"desktop,omitempty"`
}

func (s *videoComputeStore) status(ctx context.Context) (computeStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := computeStatus{
		Enabled: true, Phase: "scan",
		CPU: time.Since(s.lastCPU) < computeWorkerRecent, GPU: time.Since(s.lastGPU) < computeWorkerRecent,
		Limits: s.limits, DiskPaused: s.checkSpace() != nil,
	}
	if time.Since(s.desktopSeen) < computeWorkerRecent {
		desktop := s.desktop
		st.Desktop = &desktop
		st.GPU = desktop.GPUAvailable
	}
	err := s.db.QueryRowContext(ctx, `SELECT state,
		(SELECT count(*) FROM compute_jobs WHERE kind='scan'),
		(SELECT count(*) FROM compute_jobs WHERE kind='scan' AND (state='queued' OR (state='running' AND expires<=?))),
		(SELECT count(*) FROM compute_jobs WHERE kind='scan' AND state='running' AND expires>?),
		(SELECT count(*) FROM compute_jobs WHERE kind='scan' AND state='done'),
		(SELECT count(*) FROM compute_jobs WHERE kind='scan' AND state='done' AND attempt=0),
		(SELECT count(*) FROM compute_jobs WHERE kind='scan' AND state='failed'),
		(SELECT count(*) FROM compute_jobs j WHERE j.kind='scan' AND j.state='done' AND j.id<=
			COALESCE((SELECT cursor FROM compute_jobs WHERE kind='match'),0)),
		(SELECT count(*) FROM compute_matches),
		COALESCE((SELECT error FROM compute_jobs WHERE kind='match'),'')
		FROM compute_state WHERE id=1`, time.Now().Unix(), time.Now().Unix()).
		Scan(&st.State, &st.Total, &st.Queued, &st.Working, &st.Done, &st.Cached, &st.Failed, &st.Compared, &st.Matches, &st.ScanError)
	if st.Total == st.Done+st.Failed && st.State != "idle" {
		st.Phase = "match"
	}
	return st, err
}

func (s *videoComputeStore) setLimits(ctx context.Context, limits computeLimits) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `INSERT INTO compute_resources(id,cpu_slots,gpu_slots) VALUES(1,?,?)
		ON CONFLICT(id) DO UPDATE SET cpu_slots=excluded.cpu_slots,gpu_slots=excluded.gpu_slots`, limits.CPU, limits.GPU)
	if err == nil {
		s.limits = limits
	}
	return err
}

func (s *videoComputeStore) reportDesktop(desktop computeDesktopStatus) computeLimits {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.desktop, s.desktopSeen = desktop, time.Now()
	s.lastCPU = s.desktopSeen
	return s.limits
}

func (s *videoComputeStore) newRun(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkSpace(); err != nil {
		return err
	}
	var state string
	if err := s.db.QueryRowContext(ctx, "SELECT state FROM compute_state WHERE id=1").Scan(&state); err != nil {
		return err
	}
	if state == "running" || state == "paused" {
		return errComputeConflict
	}

	var highWater int64
	if err := DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM files").Scan(&highWater); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS compute_sources
		(file TEXT PRIMARY KEY,size INTEGER NOT NULL,mtime INTEGER NOT NULL,position INTEGER NOT NULL);
		DELETE FROM compute_sources`); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO compute_sources(file,size,mtime,position) VALUES(?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for cursor := int64(0); cursor < highWater; {
		files, err := listComputeSources(ctx, cursor, highWater)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			break
		}
		for _, file := range files {
			if _, err := stmt.ExecContext(ctx, file.File, file.Size, file.MTime, file.ID); err != nil {
				return err
			}
			cursor = file.ID
		}
	}
	// Keep committed comparison results and the cursor, including batches with
	// no matches. Changed sources receive new IDs beyond that cursor, so the
	// existing worker compares them against both the old corpus and new videos.
	if _, err := tx.ExecContext(ctx, `DELETE FROM compute_fingerprints AS p WHERE NOT EXISTS
		(SELECT 1 FROM compute_sources f WHERE f.file=p.file AND f.size=p.size AND f.mtime=p.mtime);
		DELETE FROM compute_matches WHERE a NOT IN (SELECT file FROM compute_fingerprints)
			OR b NOT IN (SELECT file FROM compute_fingerprints);
		DELETE FROM compute_reviews AS r WHERE EXISTS (SELECT 1 FROM compute_sources f
			WHERE f.file=r.file AND (f.size<>r.size OR f.mtime<>r.mtime));
		DELETE FROM compute_jobs AS j WHERE j.kind='scan' AND (j.state<>'done' OR NOT EXISTS
			(SELECT 1 FROM compute_fingerprints p WHERE p.file=j.file AND p.size=j.size AND p.mtime=j.mtime));
		UPDATE compute_jobs SET attempt=0 WHERE kind='scan';
		INSERT INTO compute_jobs(kind,file,size,mtime,state)
			SELECT 'scan',f.file,f.size,f.mtime,CASE WHEN p.file IS NULL THEN 'queued' ELSE 'done' END
			FROM compute_sources f LEFT JOIN compute_fingerprints p ON p.file=f.file
			WHERE NOT EXISTS (SELECT 1 FROM compute_jobs j WHERE j.kind='scan' AND j.file=f.file)
			ORDER BY f.position;
		INSERT INTO compute_jobs(kind) VALUES('match') ON CONFLICT(kind,file) DO UPDATE SET
			state='queued',lease='',expires=0,attempt=0,error='',executor='';
		UPDATE compute_jobs SET state='done' WHERE kind='match' AND NOT EXISTS
			(SELECT 1 FROM compute_jobs j WHERE j.kind='scan' AND (j.state<>'done' OR j.id>compute_jobs.cursor));
		UPDATE compute_state SET state=CASE WHEN EXISTS
			(SELECT 1 FROM compute_jobs WHERE kind='match' AND state='done') THEN 'done' ELSE 'running' END WHERE id=1;
		DELETE FROM compute_sources`); err != nil {
		return err
	}
	return tx.Commit()
}

func listComputeSources(ctx context.Context, cursor, highWater int64) ([]computeJob, error) {
	rows, err := DB.QueryContext(ctx, "SELECT f.id,f.uuid,f.size,f.modified_ns FROM files f WHERE "+
		activeVideoCondition+" AND f.id>? AND f.id<=? ORDER BY f.id LIMIT 128", cursor, highWater)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []computeJob
	for rows.Next() {
		var job computeJob
		if err := rows.Scan(&job.ID, &job.File, &job.Size, &job.MTime); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *videoComputeStore) setRunState(ctx context.Context, action string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var from, to string
	switch action {
	case "pause":
		from, to = "running", "paused"
	case "resume":
		from, to = "paused", "running"
	case "cancel":
		// A restart can reuse finished fingerprints. Discard leases and
		// queued batch work so an abandoned run does not continue.
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, "UPDATE compute_state SET state='cancelled' WHERE id=1 AND state IN ('running','paused')")
		if err != nil {
			return err
		}
		if count, _ := result.RowsAffected(); count == 0 {
			return errComputeConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE compute_jobs SET state='cancelled',lease='',expires=0
			WHERE kind IN ('scan','match') AND state IN ('queued','running')`); err != nil {
			return err
		}
		return tx.Commit()
	default:
		return errComputeConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE compute_state SET state=? WHERE id=1 AND state=?", to, from)
	if err != nil {
		return err
	}
	if count, _ := result.RowsAffected(); count == 0 {
		return errComputeConflict
	}
	if action == "pause" {
		// Matching spans the library, unlike an individual extract job.
		// Park it immediately at the last committed cursor.
		if _, err := tx.ExecContext(ctx, `UPDATE compute_jobs SET state='queued',lease='',expires=0,attempt=0
			WHERE kind='match' AND state='running'`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *videoComputeStore) seeWorker(executor string) {
	if executor == "gpu" {
		s.lastGPU = time.Now()
	} else {
		s.lastCPU = time.Now()
	}
}

func (s *videoComputeStore) claim(ctx context.Context, executor string) (*computeJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seeWorker(executor)
	limit := s.limits.CPU
	if executor == "gpu" {
		limit = s.limits.GPU
	}
	if limit == 0 {
		return nil, nil
	}
	if err := s.checkSpace(); err != nil {
		return nil, err
	}
	now := time.Now()
	// Expired leases are reclaimable, with a bounded number of abandoned attempts.
	if _, err := s.db.ExecContext(ctx, `UPDATE compute_jobs SET
		state=CASE WHEN attempt>=4 THEN 'failed' ELSE 'queued' END,lease='',expires=0,
		error=CASE WHEN attempt>=4 THEN '电脑多次中断，可重新扫描重试' ELSE '' END
		WHERE state='running' AND expires<=?`, now.Unix()); err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE compute_state SET state='failed' WHERE state IN ('running','paused')
		AND EXISTS (SELECT 1 FROM compute_jobs WHERE kind='match' AND state='failed')`); err != nil {
		return nil, err
	}
	condition := "kind='scan' AND cpu_only=0 AND (SELECT state FROM compute_state WHERE id=1)='running'"
	if executor == "cpu" {
		condition = `kind='preview' OR ((SELECT state FROM compute_state WHERE id=1)='running' AND
			(kind='scan' OR (kind='match' AND NOT EXISTS
				(SELECT 1 FROM compute_jobs WHERE kind='scan' AND state IN ('queued','running')))))`
	}
	lease, err := computeToken()
	if err != nil {
		return nil, err
	}
	var job computeJob
	err = s.db.QueryRowContext(ctx, `UPDATE compute_jobs SET
		state='running',attempt=attempt+1,lease=?,expires=?,executor=?,error=''
		WHERE id=(SELECT id FROM compute_jobs WHERE state='queued' AND (`+condition+`)
			AND (SELECT count(*) FROM compute_jobs WHERE state='running' AND executor=?) < ?
			ORDER BY CASE kind WHEN 'preview' THEN 0 ELSE 1 END,id LIMIT 1)
		RETURNING id,kind,file,size,mtime,lease,cursor,attempt`, lease, now.Add(computeLease).Unix(), executor, executor, limit).
		Scan(&job.ID, &job.Kind, &job.File, &job.Size, &job.MTime, &job.Lease, &job.Cursor, &job.Attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &job, err
}

func (s *videoComputeStore) jobByLease(ctx context.Context, id int64, lease string) (computeJob, string, error) {
	var job computeJob
	var executor string
	if lease == "" {
		return job, "", errComputeLease
	}
	err := s.db.QueryRowContext(ctx, `SELECT id,kind,file,size,mtime,lease,cursor,attempt,executor
		FROM compute_jobs WHERE id=? AND state='running' AND lease=? AND expires>?`, id, lease, time.Now().Unix()).
		Scan(&job.ID, &job.Kind, &job.File, &job.Size, &job.MTime, &job.Lease, &job.Cursor, &job.Attempt, &executor)
	if errors.Is(err, sql.ErrNoRows) {
		err = errComputeLease
	}
	return job, executor, err
}

func (s *videoComputeStore) renew(ctx context.Context, id int64, lease string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, executor, err := s.jobByLease(ctx, id, lease)
	if err != nil {
		return err
	}
	s.seeWorker(executor)
	_, err = s.db.ExecContext(ctx, "UPDATE compute_jobs SET expires=? WHERE id=?", time.Now().Add(computeLease).Unix(), id)
	return err
}

func (s *videoComputeStore) markFailed(ctx context.Context, job computeJob, reason string, retryCPU bool) error {
	state := "failed"
	if retryCPU {
		state = "queued"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	reason = strings.ToValidUTF8(reason[:min(len(reason), 300)], "")
	if _, err := tx.ExecContext(ctx, `UPDATE compute_jobs SET state=?,cpu_only=?,lease='',expires=0,error=? WHERE id=?`,
		state, retryCPU, reason, job.ID); err != nil {
		return err
	}
	if job.Kind == "match" {
		if _, err := tx.ExecContext(ctx, "UPDATE compute_state SET state='failed' WHERE id=1"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *videoComputeStore) queuePreview(ctx context.Context, src videoSource) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.lastCPU) >= computeWorkerRecent {
		return errors.New("电脑的 CPU 工作槽未在线")
	}
	if err := s.checkSpace(); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM compute_jobs WHERE id IN
		(SELECT id FROM compute_jobs WHERE kind='preview' AND state IN ('done','failed') ORDER BY id DESC LIMIT -1 OFFSET 64)`); err != nil {
		return err
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM compute_jobs WHERE kind='preview'
		AND state IN ('queued','running') AND file<>?`, src.id).Scan(&count); err != nil {
		return err
	}
	if count >= 64 {
		return errors.New("电脑速览队列已满")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO compute_jobs(kind,file,size,mtime) VALUES('preview',?,?,?)
		ON CONFLICT(kind,file) DO UPDATE SET size=excluded.size,mtime=excluded.mtime,
			state='queued',lease='',expires=0,attempt=0,error=''
		WHERE compute_jobs.state IN ('done','failed') OR compute_jobs.size<>excluded.size OR compute_jobs.mtime<>excluded.mtime`,
		src.id, src.info.Size(), src.modNS())
	return err
}

func (s *videoComputeStore) previewState(ctx context.Context, src videoSource) (string, string, error) {
	var state, reason string
	err := s.db.QueryRowContext(ctx, "SELECT state,error FROM compute_jobs WHERE kind='preview' AND file=? AND size=? AND mtime=?",
		src.id, src.info.Size(), src.modNS()).Scan(&state, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "idle", "", nil
	}
	return state, reason, err
}
