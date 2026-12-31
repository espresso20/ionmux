package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// ActiveJob represents a live queued or running local GPU job registered in
// SQLite WAL so separate ionmux processes (TUI, Web UI, MCP, bench) share a
// real-time view of active swarms.
type ActiveJob struct {
	ID            string    `json:"id"`
	PID           int       `json:"pid"`
	Source        string    `json:"source"` // "tui" | "web" | "mcp" | "bench" | "cli"
	State         string    `json:"state"`  // "queued" | "running"
	WorkerPool    string    `json:"worker_pool"`
	Model         string    `json:"model"`
	PromptPreview string    `json:"prompt_preview"`
	StartedAt     time.Time `json:"started_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// UpsertActiveJob registers or updates a live cross-process GPU job in SQLite WAL.
func (s *Store) UpsertActiveJob(ctx context.Context, j ActiveJob) error {
	now := time.Now().UTC()
	if j.StartedAt.IsZero() {
		j.StartedAt = now
	}
	j.UpdatedAt = now
	if j.Source == "" {
		j.Source = "cli"
	}
	if j.State == "" {
		j.State = "running"
	}
	if r := []rune(j.PromptPreview); len(r) > 120 {
		j.PromptPreview = string(r[:117]) + "..."
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO active_jobs (id, pid, source, state, worker_pool, model, prompt_preview, started_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	state = excluded.state,
	worker_pool = excluded.worker_pool,
	model = excluded.model,
	prompt_preview = excluded.prompt_preview,
	updated_at = excluded.updated_at
`, j.ID, j.PID, j.Source, j.State, j.WorkerPool, j.Model, j.PromptPreview, j.StartedAt, j.UpdatedAt)
	return err
}

// RemoveActiveJob deletes a completed/cancelled job from active_jobs.
func (s *Store) RemoveActiveJob(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM active_jobs WHERE id = ?`, id)
	return err
}

// ClearActiveJobsByPID deletes active_jobs belonging only to pid, letting
// foreign processes clean up their own rows once they abort their in-flight work.
func (s *Store) ClearActiveJobsByPID(ctx context.Context, pid int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM active_jobs WHERE pid = ?`, pid)
	return err
}

// HeartbeatActiveJobs refreshes updated_at for all active jobs owned by pid so
// legitimate long-running (>3 min) jobs are never pruned by ListActiveJobs.
func (s *Store) HeartbeatActiveJobs(ctx context.Context, pid int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE active_jobs SET updated_at = ? WHERE pid = ?`, time.Now().UTC(), pid)
	return err
}

// SignalSwarmCancel atomically increments a monotonic swarm kill generation
// counter in kv_meta so every running ionmux process (tui, web, mcp, bench)
// aborts in-flight swarm jobs without relying on wall-clock timestamps.
func (s *Store) SignalSwarmCancel(ctx context.Context) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO kv_meta (key, value) VALUES ('swarm_cancel_gen', '1')
ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)
`); err != nil {
		return 0, err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM kv_meta WHERE key = 'swarm_cancel_gen'`).Scan(&raw); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	gen, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return gen, nil
}

// SwarmCancelEpoch returns the current monotonic global swarm-kill generation
// (0, nil if never triggered). Real DB errors (e.g. SQLITE_BUSY) are surfaced
// so callers never mistake lock contention for generation 0.
func (s *Store) SwarmCancelEpoch(ctx context.Context) (int64, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv_meta WHERE key = 'swarm_cancel_gen'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	v, perr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if perr != nil {
		return 0, perr
	}
	return v, nil
}

// ListActiveJobs returns all currently running/queued jobs across all ionmux
// processes. Steady-state reads perform zero SQLite writes; stale (>3 min) or
// dead-PID rows are pruned only when observed.
func (s *Store) ListActiveJobs(ctx context.Context) ([]ActiveJob, error) {
	cutoff := time.Now().UTC().Add(-3 * time.Minute)

	rows, err := s.db.QueryContext(ctx, `
SELECT id, pid, source, state, worker_pool, model, prompt_preview, started_at, updated_at
FROM active_jobs
ORDER BY CASE WHEN state = 'running' THEN 0 ELSE 1 END, started_at ASC
LIMIT 128`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ActiveJob
	var pruneIDs []string
	for rows.Next() {
		var j ActiveJob
		if err := rows.Scan(&j.ID, &j.PID, &j.Source, &j.State, &j.WorkerPool, &j.Model, &j.PromptPreview, &j.StartedAt, &j.UpdatedAt); err != nil {
			return nil, err
		}
		if j.UpdatedAt.Before(cutoff) || !pidAlive(j.PID) {
			pruneIDs = append(pruneIDs, j.ID)
			continue
		}
		if len(out) < 64 {
			out = append(out, j)
		}
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return out, rowsErr
	}
	if len(pruneIDs) > 0 {
		placeholders := strings.Repeat("?,", len(pruneIDs))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(pruneIDs))
		for i, id := range pruneIDs {
			args[i] = id
		}
		_, _ = s.db.ExecContext(ctx, `DELETE FROM active_jobs WHERE id IN (`+placeholders+`)`, args...)
	}
	return out, nil
}
