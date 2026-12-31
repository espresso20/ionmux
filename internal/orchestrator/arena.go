package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/store"
)

const (
	maxCompeteModels       = 8
	maxJudgeCandidateBytes = 4096
	maxJudgeTotalBytes     = 24 * 1024
)

// CompeteRequest runs a sequential 16GB-safe local model tournament.
type CompeteRequest struct {
	ThreadID    string
	Prompt      string
	Models      []string
	FilePaths   []string
	Temperature *float64
	MaxTokens   int
	JudgeModel  string // Optional local judge model that scores candidates on a rubric
}

// CandidateResult is one contestant's output and telemetry in a local tournament.
type CandidateResult struct {
	Model        string `json:"model"`
	Content      string `json:"content"`
	FinishReason string `json:"finish_reason,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	TTFTMs       int64  `json:"ttft_ms"`
	LatencyMs    int64  `json:"latency_ms"`
	Error        string `json:"error,omitempty"`
}

// CompeteResult bundles all contestant outputs, optional local rubric verdict, and persistence ID.
type CompeteResult struct {
	TournamentID string            `json:"tournament_id"`
	ThreadID     string            `json:"thread_id,omitempty"`
	FilesLoaded  []string          `json:"files_loaded,omitempty"`
	BytesLoaded  int               `json:"bytes_loaded,omitempty"`
	Candidates   []CandidateResult `json:"candidates"`
	JudgeModel   string            `json:"judge_model,omitempty"`
	JudgeVerdict string            `json:"judge_verdict,omitempty"`
	Status       string            `json:"status"`
}

// ArenaEvent is emitted during a live streaming tournament.
type ArenaEvent struct {
	Type      string           `json:"type"` // model_start | model_delta | model_done | judge_start | judge_delta | done
	Index     int              `json:"index,omitempty"`
	Model     string           `json:"model,omitempty"`
	Text      string           `json:"text,omitempty"`
	Candidate *CandidateResult `json:"candidate,omitempty"`
	Result    *CompeteResult   `json:"result,omitempty"`
}

// CompeteLocal runs multiple local models sequentially on the same prompt + file_paths,
// optionally runs a structured rubric judge locally, and saves the tournament for HITL review.
func (o *Orchestrator) CompeteLocal(ctx context.Context, req CompeteRequest) (CompeteResult, error) {
	return o.CompeteLocalStream(ctx, req, nil)
}

// CompeteLocalStream runs a sequential local tournament while emitting live ArenaEvents.
func (o *Orchestrator) CompeteLocalStream(ctx context.Context, req CompeteRequest, onEvent func(ArenaEvent)) (CompeteResult, error) {
	emit := func(e ArenaEvent) {
		if onEvent != nil {
			onEvent(e)
		}
	}
	cleanTemp, err := validateTemperature(req.Temperature)
	if err != nil {
		return CompeteResult{}, err
	}
	destProfile := o.poolHardwareProfile("code-7b-spec")
	if err := validatePromptBudget(req.Prompt, destProfile); err != nil {
		return CompeteResult{}, err
	}
	effectiveMaxTokens, err := clampMaxTokensForProfile(req.MaxTokens, destProfile, "code")
	if err != nil {
		return CompeteResult{}, err
	}
	_, localProv, _ := o.providers()
	if localProv == nil {
		return CompeteResult{}, fmt.Errorf("local provider not configured")
	}

	// Trim and deduplicate candidate models case-insensitively before running.
	var models []string
	if len(req.Models) == 0 {
		models = []string{localProv.Model()}
	} else {
		seen := make(map[string]bool, len(req.Models))
		for _, raw := range req.Models {
			m := strings.TrimSpace(raw)
			if m == "" {
				continue
			}
			key := strings.ToLower(m)
			if seen[key] {
				continue
			}
			seen[key] = true
			models = append(models, m)
		}
		if len(models) == 0 {
			return CompeteResult{}, fmt.Errorf("models must contain at least one non-empty model name")
		}
	}
	if len(models) > maxCompeteModels {
		return CompeteResult{}, fmt.Errorf("too many tournament models (max %d, got %d)", maxCompeteModels, len(models))
	}

	cfg := o.Config()
	_, destRemote := o.governorForPool("code-7b-spec")
	sysPrompt := buildStaticSystemPrompt(store.LaneLocal, cfg, true, "")

	att, err := attachLocalFilesBudgeted(req.Prompt, req.FilePaths, cfg, 0, destRemote)
	if err != nil {
		return CompeteResult{}, err
	}
	competeMsgs := []llm.ChatMessage{{Role: "user", Content: att.UserPrompt}}

	candidates := make([]CandidateResult, 0, len(models))
	for idx, m := range models {
		if cerr := ctx.Err(); cerr != nil {
			return CompeteResult{}, cerr
		}
		emit(ArenaEvent{Type: "model_start", Index: idx, Model: m})

		res, ttftMs, latencyMs, callErr := o.runLocalTurn(ctx, localTurnParams{
			poolID:    "code-7b-spec",
			provider:  localProv,
			sysPrompt: sysPrompt,
			messages:  competeMsgs,
			opts: llm.ChatOptions{
				Model:       m,
				Temperature: cleanTemp,
				MaxTokens:   effectiveMaxTokens,
			},
			promptPreview: req.Prompt,
			useOpts:       true,
			onDelta: func(delta string) error {
				if delta != "" {
					emit(ArenaEvent{Type: "model_delta", Index: idx, Model: m, Text: delta})
				}
				return nil
			},
		})

		cand := CandidateResult{
			Model:        m,
			Content:      res.Content,
			FinishReason: res.FinishReason,
			Truncated:    res.Truncated,
			TTFTMs:       ttftMs,
			LatencyMs:    latencyMs,
		}
		if callErr != nil {
			cand.Error = scrubSecretText(callErr.Error())
		}
		candidates = append(candidates, cand)
		cCopy := cand
		emit(ArenaEvent{Type: "model_done", Index: idx, Model: m, Candidate: &cCopy})
	}

	var verdict string
	if strings.TrimSpace(req.JudgeModel) != "" && len(candidates) > 1 && ctx.Err() == nil {
		emit(ArenaEvent{Type: "judge_start", Model: strings.TrimSpace(req.JudgeModel)})
		verdict = o.runLocalRubricJudge(ctx, req.JudgeModel, req.Prompt, candidates, func(delta string) error {
			if delta != "" {
				emit(ArenaEvent{Type: "judge_delta", Model: strings.TrimSpace(req.JudgeModel), Text: delta})
			}
			return nil
		})
	}

	saved := store.Tournament{
		ThreadID:   req.ThreadID,
		JudgeModel: strings.TrimSpace(req.JudgeModel),
		Status:     "pending_hitl",
	}
	if o.store != nil {
		cJSON, _ := json.Marshal(candidates)
		saved, err = o.store.SaveTournament(ctx, store.Tournament{
			ThreadID:       req.ThreadID,
			Prompt:         req.Prompt,
			CandidatesJSON: string(cJSON),
			JudgeModel:     strings.TrimSpace(req.JudgeModel),
			JudgeVerdict:   verdict,
			Status:         "pending_hitl",
		})
		if err != nil {
			return CompeteResult{}, err
		}
	}

	final := CompeteResult{
		TournamentID: saved.ID,
		ThreadID:     req.ThreadID,
		FilesLoaded:  att.FilesLoaded,
		BytesLoaded:  att.BytesLoaded,
		Candidates:   candidates,
		JudgeModel:   saved.JudgeModel,
		JudgeVerdict: verdict,
		Status:       saved.Status,
	}
	emit(ArenaEvent{Type: "done", Result: &final})
	return final, nil
}

// AdoptTournamentWinner marks the chosen contestant as winner and appends its answer into the thread.
func (o *Orchestrator) AdoptTournamentWinner(ctx context.Context, tournamentID, winnerModel string) error {
	if o.store == nil {
		return fmt.Errorf("ionmux store is not initialized")
	}
	t, err := o.store.GetTournament(ctx, tournamentID)
	if err != nil {
		return err
	}
	if t.ThreadID != "" {
		if _, err := o.store.GetThread(ctx, t.ThreadID); err != nil {
			return fmt.Errorf("tournament thread not found: %w", err)
		}
	}
	var cands []CandidateResult
	if err := json.Unmarshal([]byte(t.CandidatesJSON), &cands); err != nil {
		return fmt.Errorf("parse tournament candidates: %w", err)
	}

	var chosen *CandidateResult
	for i := range cands {
		if cands[i].Model == winnerModel {
			chosen = &cands[i]
			break
		}
	}
	if chosen == nil {
		return fmt.Errorf("candidate model not found in tournament: %s", winnerModel)
	}
	if err := o.store.AdoptTournamentWinner(ctx, tournamentID, winnerModel); err != nil {
		return err
	}
	if t.ThreadID != "" {
		_, _ = o.store.AddMessage(ctx, store.Message{
			ThreadID: t.ThreadID,
			Role:     "user",
			Lane:     "orchestrator",
			Model:    "Fan-Out Prompt",
			Content:  t.Prompt,
		})
		_, _ = o.store.AddMessage(ctx, store.Message{
			ThreadID:  t.ThreadID,
			Role:      "assistant",
			Lane:      store.LaneLocal,
			Model:     chosen.Model + " (Fan-Out Selected)",
			Content:   chosen.Content,
			TTFTMs:    chosen.TTFTMs,
			LatencyMs: chosen.LatencyMs,
		})
	}
	return nil
}

func truncateJudgeText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "\n...[truncated for judge budget]"
}

func (o *Orchestrator) runLocalRubricJudge(ctx context.Context, judgeModel, prompt string, cands []CandidateResult, onDelta llm.StreamCallback) string {
	var b strings.Builder
	b.WriteString("Evaluate the following candidate solutions for the task below using this strict rubric:\n")
	b.WriteString("1. Correctness (1-10)\n2. Cleanliness & Readability (1-10)\n3. Logic & Edge Cases (1-10)\n")
	b.WriteString("End with a single line: WINNER: <exact model name> and a 1-sentence reason.\n\n")
	b.WriteString("TASK:\n" + truncateJudgeText(prompt, 4096) + "\n")
	perCandCap := maxJudgeCandidateBytes
	if len(cands) > 0 {
		avail := (maxJudgeTotalBytes - b.Len()) / len(cands)
		if avail < 512 {
			avail = 512
		}
		if avail < perCandCap {
			perCandCap = avail
		}
	}
	for i, c := range cands {
		b.WriteString(fmt.Sprintf("\n--- CANDIDATE %d: %s (ttft=%dms, total=%dms, truncated=%v) ---\n", i+1, c.Model, c.TTFTMs, c.LatencyMs, c.Truncated))
		if c.Error != "" {
			b.WriteString("ERROR: " + truncateJudgeText(c.Error, 512) + "\n")
		} else {
			b.WriteString(truncateJudgeText(c.Content, perCandCap) + "\n")
		}
	}

	_, localProv, _ := o.providers()
	if localProv == nil {
		return "Local judge error: no local provider configured"
	}
	zero := 0.0
	judgePrompt := b.String()
	res, _, _, err := o.runLocalTurn(ctx, localTurnParams{
		poolID:    "code-7b-spec",
		provider:  localProv,
		sysPrompt: "You are a strict senior code reviewer judging local model outputs.",
		messages:  []llm.ChatMessage{{Role: "user", Content: judgePrompt}},
		opts: llm.ChatOptions{
			Model:       judgeModel,
			Temperature: &zero,
			MaxTokens:   512,
		},
		promptPreview: "Rubric judge: " + prompt,
		useOpts:       true,
		onDelta:       onDelta,
	})
	if err != nil {
		return "Local judge error: " + scrubSecretText(err.Error())
	}
	return res.Content
}
