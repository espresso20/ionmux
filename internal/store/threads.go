package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Thread struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	ActiveLane   string    `json:"active_lane"`
	PeerThreadID string    `json:"peer_thread_id,omitempty"`
	Hidden       bool      `json:"hidden,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Message struct {
	ID         string    `json:"id"`
	ThreadID   string    `json:"thread_id"`
	Role       string    `json:"role"` // user | assistant | system
	Lane       string    `json:"lane"` // cloud | local | system
	Model      string    `json:"model"`
	Content    string    `json:"content"`
	HITLReason string    `json:"hitl_reason,omitempty"`
	TTFTMs     int64     `json:"ttft_ms,omitempty"`
	LatencyMs  int64     `json:"latency_ms,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type Handoff struct {
	ID        string    `json:"id"`
	ThreadID  string    `json:"thread_id"`
	FromLane  string    `json:"from_lane"`
	ToLane    string    `json:"to_lane"`
	Reason    string    `json:"reason"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) CreateThread(ctx context.Context, title, lane string) (Thread, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(title) == "" {
		title = "New Bench Session"
	}
	t := Thread{
		ID:         newID("thr"),
		Title:      strings.TrimSpace(title),
		ActiveLane: normalizeLane(lane),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO threads (id, title, active_lane, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		t.ID, t.Title, t.ActiveLane, t.CreatedAt, t.UpdatedAt,
	)
	return t, err
}

func (s *Store) CreateFanOutPair(ctx context.Context, title string) (Thread, Thread, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(title) == "" {
		title = "Fan-Out Session"
	}
	idA := newID("thr")
	idB := newID("thr")

	thrA := Thread{
		ID:           idA,
		Title:        strings.TrimSpace(title),
		ActiveLane:   LaneLocal,
		PeerThreadID: idB,
		Hidden:       false,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	thrB := Thread{
		ID:           idB,
		Title:        strings.TrimSpace(title) + " (Lane B)",
		ActiveLane:   LaneLocal,
		PeerThreadID: idA,
		Hidden:       true,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return thrA, thrB, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO threads (id, title, active_lane, peer_thread_id, hidden, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		thrA.ID, thrA.Title, thrA.ActiveLane, thrA.PeerThreadID, 0, thrA.CreatedAt, thrA.UpdatedAt,
	); err != nil {
		return thrA, thrB, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO threads (id, title, active_lane, peer_thread_id, hidden, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		thrB.ID, thrB.Title, thrB.ActiveLane, thrB.PeerThreadID, 1, thrB.CreatedAt, thrB.UpdatedAt,
	); err != nil {
		return thrA, thrB, err
	}
	if err := tx.Commit(); err != nil {
		return thrA, thrB, err
	}
	return thrA, thrB, nil
}

func (s *Store) ListThreads(ctx context.Context, limit int) ([]Thread, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, active_lane, peer_thread_id, hidden, created_at, updated_at
		 FROM threads WHERE hidden = 0 ORDER BY updated_at DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Thread
	for rows.Next() {
		var t Thread
		var hidden int
		if err := rows.Scan(&t.ID, &t.Title, &t.ActiveLane, &t.PeerThreadID, &hidden, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.Hidden = hidden != 0
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetThread(ctx context.Context, id string) (Thread, error) {
	var t Thread
	var hidden int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, title, active_lane, peer_thread_id, hidden, created_at, updated_at FROM threads WHERE id = ?`, id,
	).Scan(&t.ID, &t.Title, &t.ActiveLane, &t.PeerThreadID, &hidden, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("thread not found: %s", id)
	}
	t.Hidden = hidden != 0
	return t, err
}

func (s *Store) SetThreadLane(ctx context.Context, threadID, lane string) error {
	lane = normalizeLane(lane)
	res, err := s.db.ExecContext(ctx,
		`UPDATE threads SET active_lane = ?, updated_at = ? WHERE id = ?`,
		lane, time.Now().UTC(), threadID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("thread not found: %s", threadID)
	}
	return nil
}

func (s *Store) DeleteThread(ctx context.Context, threadID string) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return fmt.Errorf("thread id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Collect both the thread and any linked fan-out peer so their tournaments
	// are cascade-cleaned together.
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM threads WHERE id = ? OR (peer_thread_id != '' AND peer_thread_id = ?)`,
		threadID, threadID,
	)
	if err != nil {
		return err
	}
	var targetIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		targetIDs = append(targetIDs, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if len(targetIDs) > 0 {
		placeholders := strings.Repeat("?,", len(targetIDs))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(targetIDs))
		for i, id := range targetIDs {
			args[i] = id
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM tournaments WHERE thread_id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE id = ? OR (peer_thread_id != '' AND peer_thread_id = ?)`, threadID, threadID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) AddMessage(ctx context.Context, m Message) (Message, error) {
	if m.ID == "" {
		m.ID = newID("msg")
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return m, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO messages (id, thread_id, role, lane, model, content, hitl_reason, ttft_ms, latency_ms, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.ThreadID, m.Role, m.Lane, m.Model, m.Content, m.HITLReason, m.TTFTMs, m.LatencyMs, m.CreatedAt,
	); err != nil {
		return m, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET updated_at = ? WHERE id = ?`, m.CreatedAt, m.ThreadID); err != nil {
		return m, err
	}
	if err := tx.Commit(); err != nil {
		return m, err
	}
	return m, nil
}

func (s *Store) ListMessages(ctx context.Context, threadID string, limit int) ([]Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	// Fetch the latest `limit` messages (with rowid tie-breaking for coarse OS clocks),
	// then return them in chronological ASC order.
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, thread_id, role, lane, model, content, hitl_reason, ttft_ms, latency_ms, created_at
		 FROM (
		   SELECT rowid AS _rid, id, thread_id, role, lane, model, content, hitl_reason, ttft_ms, latency_ms, created_at
		   FROM messages WHERE thread_id = ? ORDER BY created_at DESC, _rid DESC LIMIT ?
		 ) ORDER BY created_at ASC, _rid ASC`,
		threadID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.Role, &m.Lane, &m.Model, &m.Content, &m.HITLReason, &m.TTFTMs, &m.LatencyMs, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) CreateHandoff(ctx context.Context, threadID, fromLane, toLane, reason string) (Handoff, error) {
	h := Handoff{
		ID:        newID("hitl"),
		ThreadID:  threadID,
		FromLane:  normalizeLane(fromLane),
		ToLane:    normalizeLane(toLane),
		Reason:    strings.TrimSpace(reason),
		Status:    HandoffPending,
		CreatedAt: time.Now().UTC(),
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO handoffs (id, thread_id, from_lane, to_lane, reason, status, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		h.ID, h.ThreadID, h.FromLane, h.ToLane, h.Reason, h.Status, h.CreatedAt,
	)
	return h, err
}

func (s *Store) PendingHandoff(ctx context.Context, threadID string) (*Handoff, error) {
	var h Handoff
	err := s.db.QueryRowContext(ctx, `
		SELECT id, thread_id, from_lane, to_lane, reason, status, created_at
		FROM handoffs
		WHERE thread_id = ? AND status = ?
		ORDER BY created_at DESC LIMIT 1`,
		threadID, HandoffPending,
	).Scan(&h.ID, &h.ThreadID, &h.FromLane, &h.ToLane, &h.Reason, &h.Status, &h.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func (s *Store) ResolveHandoffs(ctx context.Context, threadID, status string) error {
	if status == "" {
		status = HandoffTakenOver
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE handoffs SET status = ? WHERE thread_id = ? AND status = ?`,
		status, threadID, HandoffPending,
	)
	return err
}
