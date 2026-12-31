package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type Tournament struct {
	ID             string    `json:"id"`
	ThreadID       string    `json:"thread_id"`
	Prompt         string    `json:"prompt"`
	CandidatesJSON string    `json:"candidates_json"`
	JudgeModel     string    `json:"judge_model,omitempty"`
	JudgeVerdict   string    `json:"judge_verdict,omitempty"`
	WinnerModel    string    `json:"winner_model,omitempty"`
	Status         string    `json:"status"` // pending_hitl | adopted
	CreatedAt      time.Time `json:"created_at"`
}

func (s *Store) SaveTournament(ctx context.Context, t Tournament) (Tournament, error) {
	if t.ID == "" {
		t.ID = newID("trn")
	}
	if t.Status == "" {
		t.Status = "pending_hitl"
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO tournaments (id, thread_id, prompt, candidates_json, judge_model, judge_verdict, winner_model, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.ThreadID, t.Prompt, t.CandidatesJSON, t.JudgeModel, t.JudgeVerdict, t.WinnerModel, t.Status, t.CreatedAt,
	)
	return t, err
}

func (s *Store) GetTournament(ctx context.Context, id string) (Tournament, error) {
	var t Tournament
	err := s.db.QueryRowContext(ctx, `
		SELECT id, thread_id, prompt, candidates_json, judge_model, judge_verdict, winner_model, status, created_at
		FROM tournaments WHERE id = ?`, id,
	).Scan(&t.ID, &t.ThreadID, &t.Prompt, &t.CandidatesJSON, &t.JudgeModel, &t.JudgeVerdict, &t.WinnerModel, &t.Status, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("tournament not found: %s", id)
	}
	return t, err
}

func (s *Store) AdoptTournamentWinner(ctx context.Context, id, winnerModel string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE tournaments SET winner_model = ?, status = 'adopted' WHERE id = ? AND status = 'pending_hitl'`,
		winnerModel, id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("tournament %s is already adopted or not found", id)
	}
	return nil
}
