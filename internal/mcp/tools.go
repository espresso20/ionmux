package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/espresso20/ionmux/internal/orchestrator"
	"github.com/espresso20/ionmux/internal/store"
)

const (
	maxMCPBatchTasks    = 64
	maxMCPCompeteModels = 8
	minMCPCompeteModels = 2
)

type toolSpec struct {
	name        string
	description string
	inputSchema map[string]any
	invoke      func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error)
}

func requireStore(s *Server) (*store.Store, error) {
	if s == nil || s.orch == nil || s.orch.Store() == nil {
		return nil, fmt.Errorf("ionmux store is not initialized")
	}
	return s.orch.Store(), nil
}

var mcpTools = []toolSpec{
	{
		name:        "ionmux_status",
		description: "Check live availability and active models for both the Cloud orchestrator and Local GPU engine (MLX, vLLM, SGLang, llama-server, Ollama, or LAN workers).",
		inputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		invoke: func(ctx context.Context, s *Server, _ json.RawMessage) (string, error) {
			return toJSON(s.orch.Status(ctx))
		},
	},
	{
		name:        "ionmux_list_threads",
		description: "List ionmux conversation threads with their current active lane (cloud or local).",
		inputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		invoke: func(ctx context.Context, s *Server, _ json.RawMessage) (string, error) {
			st, err := requireStore(s)
			if err != nil {
				return "", err
			}
			threads, err := st.ListThreads(ctx, 50)
			if err != nil {
				return "", err
			}
			return toJSON(threads)
		},
	},
	{
		name:        "ionmux_create_thread",
		description: "Create a new ionmux thread in either the cloud or local lane.",
		inputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title": map[string]any{"type": "string"},
				"lane":  map[string]any{"type": "string", "enum": []string{"cloud", "local"}},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			st, err := requireStore(s)
			if err != nil {
				return "", err
			}
			var a struct {
				Title string `json:"title"`
				Lane  string `json:"lane"`
			}
			if err := decodeOptionalArgs(rawArgs, &a); err != nil {
				return "", err
			}
			t, err := st.CreateThread(ctx, a.Title, a.Lane)
			if err != nil {
				return "", err
			}
			return toJSON(t)
		},
	},
	{
		name:        "ionmux_get_thread",
		description: "Fetch a thread's messages and any pending HITL handoff.",
		inputSchema: map[string]any{
			"type":       "object",
			"required":   []string{"thread_id"},
			"properties": map[string]any{"thread_id": map[string]any{"type": "string"}},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			st, err := requireStore(s)
			if err != nil {
				return "", err
			}
			var a struct {
				ThreadID string `json:"thread_id"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || strings.TrimSpace(a.ThreadID) == "" {
				return "", fmt.Errorf("thread_id is required")
			}
			t, err := st.GetThread(ctx, a.ThreadID)
			if err != nil {
				return "", err
			}
			msgs, err := st.ListMessages(ctx, a.ThreadID, 100)
			if err != nil {
				return "", fmt.Errorf("list messages: %w", err)
			}
			handoff, err := st.PendingHandoff(ctx, a.ThreadID)
			if err != nil {
				return "", fmt.Errorf("pending handoff: %w", err)
			}
			return toJSON(map[string]any{
				"thread":          t,
				"messages":        msgs,
				"pending_handoff": handoff,
			})
		},
	},
	{
		name:        "ionmux_ask_local",
		description: "Delegate a targeted coding or technical subtask to your local GPU to save paid cloud tokens. Pick tier='fast' for file/log parsing, JSON/regex extraction, boilerplate, or summaries; tier='code' for well-specified functions, unit tests, or C/Go/Python snippets; tier='reason' for step-by-step reasoning. Pass file_paths so ionmux reads files off disk with 0 cloud tokens. Keep high-level architecture and final review in the cloud.",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"prompt"},
			"properties": map[string]any{
				"thread_id":   map[string]any{"type": "string"},
				"prompt":      map[string]any{"type": "string"},
				"tier":        map[string]any{"type": "string", "enum": []string{"fast", "code", "reason"}},
				"model":       map[string]any{"type": "string"},
				"file_paths":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"temperature": map[string]any{"type": "number"},
				"max_tokens":  map[string]any{"type": "integer"},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			var a struct {
				ThreadID    string   `json:"thread_id"`
				Prompt      string   `json:"prompt"`
				Tier        string   `json:"tier"`
				Model       string   `json:"model"`
				FilePaths   []string `json:"file_paths"`
				Temperature *float64 `json:"temperature"`
				MaxTokens   int      `json:"max_tokens"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || strings.TrimSpace(a.Prompt) == "" {
				return "", fmt.Errorf("prompt is required")
			}
			res, err := s.orch.AskLocal(ctx, orchestrator.LocalSubtaskRequest{
				ThreadID:    a.ThreadID,
				Prompt:      a.Prompt,
				Tier:        a.Tier,
				Model:       a.Model,
				FilePaths:   a.FilePaths,
				Temperature: a.Temperature,
				MaxTokens:   a.MaxTokens,
			})
			if err != nil {
				return "", err
			}
			return toJSON(res)
		},
	},
	{
		name:        "ionmux_batch_local",
		description: "Fan out multiple independent targeted subtasks across your local/LAN GPU worker pool in one call to save cloud tokens and wall-clock time. Groups shared-file tasks together for KV-cache prefix reuse and scales concurrency to your hardware.",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"tasks"},
			"properties": map[string]any{
				"tasks": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type":     "object",
						"required": []string{"prompt"},
						"properties": map[string]any{
							"id":          map[string]any{"type": "string"},
							"tier":        map[string]any{"type": "string", "enum": []string{"fast", "code", "reason"}},
							"model":       map[string]any{"type": "string"},
							"prompt":      map[string]any{"type": "string"},
							"file_paths":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
							"temperature": map[string]any{"type": "number"},
							"max_tokens":  map[string]any{"type": "integer"},
						},
					},
				},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			var a struct {
				Tasks []orchestrator.BatchLocalTask `json:"tasks"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || len(a.Tasks) == 0 {
				return "", fmt.Errorf("tasks array is required and must be non-empty")
			}
			if len(a.Tasks) > maxMCPBatchTasks {
				return "", fmt.Errorf("batch exceeds maximum of %d tasks (got %d)", maxMCPBatchTasks, len(a.Tasks))
			}
			return toJSON(s.orch.BatchLocal(ctx, a.Tasks))
		},
	},
	{
		name:        "ionmux_summarize_files",
		description: "Read one or more local files off disk and return either a local GPU summary (mode='llm', default) or a zero-GPU deterministic compressed view via log template folding, two-zone code folding, or entropy pruning (mode='compress', default 16 KiB / max 64 KiB, secrets redacted).",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"file_paths"},
			"properties": map[string]any{
				"file_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"focus":      map[string]any{"type": "string"},
				"tier":       map[string]any{"type": "string", "enum": []string{"fast", "code"}},
				"mode":       map[string]any{"type": "string", "enum": []string{"llm", "compress"}},
				"max_bytes":  map[string]any{"type": "integer"},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			var a struct {
				FilePaths []string `json:"file_paths"`
				Focus     string   `json:"focus"`
				Tier      string   `json:"tier"`
				Mode      string   `json:"mode"`
				MaxBytes  int      `json:"max_bytes"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || len(a.FilePaths) == 0 {
				return "", fmt.Errorf("file_paths is required")
			}
			focus := strings.TrimSpace(a.Focus)
			mode := strings.ToLower(strings.TrimSpace(a.Mode))
			if mode == "compress" {
				res, err := s.orch.CompressFiles(ctx, a.FilePaths, focus, a.MaxBytes)
				if err != nil {
					return "", err
				}
				return toJSON(res)
			}
			if mode != "" && mode != "llm" {
				return "", fmt.Errorf("invalid mode %q: use 'llm' or 'compress'", a.Mode)
			}
			temp := 0.1
			if focus == "" {
				focus = "Summarize the exported types, functions, side effects, and key logic concisely."
			}
			tier := strings.TrimSpace(a.Tier)
			if tier == "" {
				tier = "fast"
			}
			res, err := s.orch.AskLocal(ctx, orchestrator.LocalSubtaskRequest{
				Prompt:      focus,
				Tier:        tier,
				FilePaths:   a.FilePaths,
				Temperature: &temp,
				MaxTokens:   800,
			})
			if err != nil {
				return "", err
			}
			return toJSON(res)
		},
	},
	{
		name:        "ionmux_compete_local",
		description: "Run 2+ local models sequentially on the same prompt and optional file_paths, optionally score them with a local judge_model, and save the tournament in SQLite so you can adopt a winner with ionmux_adopt_winner.",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"prompt", "models"},
			"properties": map[string]any{
				"thread_id":   map[string]any{"type": "string"},
				"prompt":      map[string]any{"type": "string"},
				"models":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"file_paths":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"temperature": map[string]any{"type": "number"},
				"max_tokens":  map[string]any{"type": "integer"},
				"judge_model": map[string]any{"type": "string"},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			var a struct {
				ThreadID    string   `json:"thread_id"`
				Prompt      string   `json:"prompt"`
				Models      []string `json:"models"`
				FilePaths   []string `json:"file_paths"`
				Temperature *float64 `json:"temperature"`
				MaxTokens   int      `json:"max_tokens"`
				JudgeModel  string   `json:"judge_model"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || strings.TrimSpace(a.Prompt) == "" {
				return "", fmt.Errorf("prompt is required")
			}
			seenModels := make(map[string]bool, len(a.Models))
			dedupModels := make([]string, 0, len(a.Models))
			for _, raw := range a.Models {
				m := strings.TrimSpace(raw)
				if m == "" {
					continue
				}
				k := strings.ToLower(m)
				if seenModels[k] {
					continue
				}
				seenModels[k] = true
				dedupModels = append(dedupModels, m)
			}
			if len(dedupModels) < minMCPCompeteModels {
				return "", fmt.Errorf("models must include at least %d candidate models (distinct, non-empty)", minMCPCompeteModels)
			}
			if len(dedupModels) > maxMCPCompeteModels {
				return "", fmt.Errorf("models exceeds maximum of %d candidates (got %d)", maxMCPCompeteModels, len(dedupModels))
			}
			res, err := s.orch.CompeteLocal(ctx, orchestrator.CompeteRequest{
				ThreadID:    a.ThreadID,
				Prompt:      a.Prompt,
				Models:      dedupModels,
				FilePaths:   a.FilePaths,
				Temperature: a.Temperature,
				MaxTokens:   a.MaxTokens,
				JudgeModel:  a.JudgeModel,
			})
			if err != nil {
				return "", err
			}
			return toJSON(res)
		},
	},
	{
		name:        "ionmux_adopt_winner",
		description: "Adopt the winning candidate from a local tournament into its thread.",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"tournament_id", "winner_model"},
			"properties": map[string]any{
				"tournament_id": map[string]any{"type": "string"},
				"winner_model":  map[string]any{"type": "string"},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			if _, err := requireStore(s); err != nil {
				return "", err
			}
			var a struct {
				TournamentID string `json:"tournament_id"`
				WinnerModel  string `json:"winner_model"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || strings.TrimSpace(a.TournamentID) == "" || strings.TrimSpace(a.WinnerModel) == "" {
				return "", fmt.Errorf("tournament_id and winner_model are required")
			}
			if err := s.orch.AdoptTournamentWinner(ctx, a.TournamentID, a.WinnerModel); err != nil {
				return "", err
			}
			return toJSON(map[string]any{"adopted": a.WinnerModel, "tournament_id": a.TournamentID})
		},
	},
	{
		name:        "ionmux_delete_thread",
		description: "Delete a ionmux conversation thread and its messages.",
		inputSchema: map[string]any{
			"type":       "object",
			"required":   []string{"thread_id"},
			"properties": map[string]any{"thread_id": map[string]any{"type": "string"}},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			st, err := requireStore(s)
			if err != nil {
				return "", err
			}
			var a struct {
				ThreadID string `json:"thread_id"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || strings.TrimSpace(a.ThreadID) == "" {
				return "", fmt.Errorf("thread_id is required")
			}
			if err := st.DeleteThread(ctx, a.ThreadID); err != nil {
				return "", err
			}
			return toJSON(map[string]any{"deleted": a.ThreadID})
		},
	},
	{
		name:        "ionmux_request_hitl",
		description: "Pause cloud orchestration and queue a Human-in-the-Loop (HITL) local takeover handoff on the thread (visible in ionmux TUI and ionmux_get_thread).",
		inputSchema: map[string]any{
			"type":     "object",
			"required": []string{"thread_id", "reason"},
			"properties": map[string]any{
				"thread_id": map[string]any{"type": "string"},
				"reason":    map[string]any{"type": "string"},
			},
		},
		invoke: func(ctx context.Context, s *Server, rawArgs json.RawMessage) (string, error) {
			if _, err := requireStore(s); err != nil {
				return "", err
			}
			var a struct {
				ThreadID string `json:"thread_id"`
				Reason   string `json:"reason"`
			}
			if err := json.Unmarshal(rawArgs, &a); err != nil || strings.TrimSpace(a.ThreadID) == "" {
				return "", fmt.Errorf("thread_id is required")
			}
			if strings.TrimSpace(a.Reason) == "" {
				a.Reason = "Human-in-the-loop takeover requested by orchestrator"
			}
			h, err := s.orch.RequestHITL(ctx, a.ThreadID, a.Reason)
			if err != nil {
				return "", err
			}
			return toJSON(h)
		},
	},
}

var mcpToolByName = func() map[string]toolSpec {
	m := make(map[string]toolSpec, len(mcpTools))
	for _, t := range mcpTools {
		m[t.name] = t
	}
	return m
}()

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (string, error) {
	spec, ok := mcpToolByName[name]
	if !ok {
		return "", fmt.Errorf("unknown tool: %s", name)
	}
	return spec.invoke(ctx, s, rawArgs)
}

func toolDefinitions() []map[string]any {
	defs := make([]map[string]any, 0, len(mcpTools))
	for _, t := range mcpTools {
		defs = append(defs, map[string]any{
			"name":        t.name,
			"description": t.description,
			"inputSchema": t.inputSchema,
		})
	}
	return defs
}

func decodeOptionalArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(trimmed, dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func toJSON(v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode JSON: %w", err)
	}
	return string(b), nil
}
