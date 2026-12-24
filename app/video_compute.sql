-- All data here is derived from the main file catalog. This database has its own
-- page limit and short rollback-journal transactions.
CREATE TABLE IF NOT EXISTS compute_state (
	id INTEGER PRIMARY KEY CHECK (id=1),
	state TEXT NOT NULL DEFAULT 'idle'
);
INSERT OR IGNORE INTO compute_state(id) VALUES(1);
CREATE TABLE IF NOT EXISTS compute_resources (
	id INTEGER PRIMARY KEY CHECK (id=1),
	cpu_slots INTEGER NOT NULL,
	gpu_slots INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS compute_jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	kind TEXT NOT NULL,
	file TEXT NOT NULL DEFAULT '',
	size INTEGER NOT NULL DEFAULT 0,
	mtime INTEGER NOT NULL DEFAULT 0,
	state TEXT NOT NULL DEFAULT 'queued',
	attempt INTEGER NOT NULL DEFAULT 0,
	lease TEXT NOT NULL DEFAULT '',
	expires INTEGER NOT NULL DEFAULT 0,
	executor TEXT NOT NULL DEFAULT '',
	cpu_only INTEGER NOT NULL DEFAULT 0,
	cursor INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS compute_job_queue ON compute_jobs(state, kind, id);
CREATE UNIQUE INDEX IF NOT EXISTS compute_job_source ON compute_jobs(kind,file);
CREATE TABLE IF NOT EXISTS compute_fingerprints (
	file TEXT PRIMARY KEY,
	size INTEGER NOT NULL,
	mtime INTEGER NOT NULL,
	duration_ms INTEGER NOT NULL,
	step_ms INTEGER NOT NULL,
	data BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS compute_matches (
	a TEXT NOT NULL,
	b TEXT NOT NULL,
	kind TEXT NOT NULL,
	start_a INTEGER NOT NULL,
	end_a INTEGER NOT NULL,
	start_b INTEGER NOT NULL,
	end_b INTEGER NOT NULL,
	frames INTEGER NOT NULL,
	PRIMARY KEY(a,b)
);
CREATE TABLE IF NOT EXISTS compute_reviews (
	file TEXT PRIMARY KEY,
	size INTEGER NOT NULL,
	mtime INTEGER NOT NULL,
	review TEXT NOT NULL CHECK (review IN ('keep','ignore'))
);
