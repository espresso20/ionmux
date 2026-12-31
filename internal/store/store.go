package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const (
	LaneCloud = "cloud"
	LaneLocal = "local"

	HandoffPending   = "pending"
	HandoffTakenOver = "taken_over"
	HandoffResolved  = "resolved"
)

type Stats struct {
	LocalTurns   int `json:"local_turns"`
	TotalThreads int `json:"total_threads"`
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	dsn := ":memory:?_pragma=foreign_keys(1)"
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
		// Pre-create with 0600 before sqlite opens it so the DB file is never
		// momentarily world-readable under a permissive umask.
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
			_ = f.Close()
		}
		_ = os.Chmod(path, 0o600)

		absPath, err := filepath.Abs(path)
		if err != nil {
			absPath = path
		}
		slashPath := filepath.ToSlash(absPath)
		if len(slashPath) >= 2 && slashPath[1] == ':' {
			slashPath = "/" + slashPath
		}
		u := &url.URL{
			Scheme:   "file",
			Path:     slashPath,
			RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)",
		}
		dsn = u.String()
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if path != ":memory:" {
		_ = os.Chmod(path, 0o600)
		_ = os.Chmod(path+"-wal", 0o600)
		_ = os.Chmod(path+"-shm", 0o600)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) QuickStats(ctx context.Context) (Stats, error) {
	var st Stats
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE role = 'assistant' AND lane = 'local'`).Scan(&st.LocalTurns); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE hidden = 0`).Scan(&st.TotalThreads); err != nil {
		return st, err
	}
	return st, nil
}

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS threads (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	active_lane TEXT NOT NULL DEFAULT 'cloud',
	peer_thread_id TEXT NOT NULL DEFAULT '',
	hidden INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS messages (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	role TEXT NOT NULL,
	lane TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL,
	hitl_reason TEXT NOT NULL DEFAULT '',
	ttft_ms INTEGER NOT NULL DEFAULT 0,
	latency_ms INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_thread_time ON messages(thread_id, created_at);

CREATE TABLE IF NOT EXISTS handoffs (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	from_lane TEXT NOT NULL,
	to_lane TEXT NOT NULL,
	reason TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_handoffs_thread_status ON handoffs(thread_id, status, created_at);

CREATE TABLE IF NOT EXISTS tournaments (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL DEFAULT '',
	prompt TEXT NOT NULL,
	candidates_json TEXT NOT NULL,
	judge_model TEXT NOT NULL DEFAULT '',
	judge_verdict TEXT NOT NULL DEFAULT '',
	winner_model TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'pending_hitl',
	created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tournaments_thread_time ON tournaments(thread_id, created_at);

CREATE TABLE IF NOT EXISTS active_jobs (
	id TEXT PRIMARY KEY,
	pid INTEGER NOT NULL,
	source TEXT NOT NULL DEFAULT 'cli',
	state TEXT NOT NULL DEFAULT 'running',
	worker_pool TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	prompt_preview TEXT NOT NULL DEFAULT '',
	started_at DATETIME NOT NULL,
	updated_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_active_jobs_updated ON active_jobs(updated_at);

CREATE TABLE IF NOT EXISTS kv_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate sqlite: %w", err)
	}

	// Upgrade older databases that predate newer columns without silently masking real errors.
	colMigrations := []struct {
		table, col, ddl string
	}{
		{"messages", "ttft_ms", `ALTER TABLE messages ADD COLUMN ttft_ms INTEGER NOT NULL DEFAULT 0`},
		{"messages", "latency_ms", `ALTER TABLE messages ADD COLUMN latency_ms INTEGER NOT NULL DEFAULT 0`},
		{"threads", "peer_thread_id", `ALTER TABLE threads ADD COLUMN peer_thread_id TEXT NOT NULL DEFAULT ''`},
		{"threads", "hidden", `ALTER TABLE threads ADD COLUMN hidden INTEGER NOT NULL DEFAULT 0`},
	}
	for _, m := range colMigrations {
		exists, err := s.hasColumn(m.table, m.col)
		if err != nil {
			return fmt.Errorf("check column %s.%s: %w", m.table, m.col, err)
		}
		if !exists {
			if _, err := s.db.Exec(m.ddl); err != nil {
				return fmt.Errorf("migrate column %s.%s: %w", m.table, m.col, err)
			}
		}
	}
	return nil
}

func (s *Store) hasColumn(table, col string) (bool, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&count)
	return count > 0, err
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func normalizeLane(lane string) string {
	if lane == LaneLocal {
		return LaneLocal
	}
	return LaneCloud
}
