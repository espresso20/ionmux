package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ionmux-store-test-*")
	if err != nil {
		_, _ = os.Stderr.WriteString("TestMain MkdirTemp: " + err.Error() + "\n")
		os.Exit(1)
	}
	_ = os.Setenv("HOME", tmp)
	_ = os.Setenv("USERPROFILE", tmp)
	_ = os.Setenv("APPDATA", tmp)
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

func TestStoreLifecycleAndHandoffs(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ionmux_test.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create and list threads.
	thr, err := st.CreateThread(ctx, "QA Bench", LaneCloud)
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	threads, err := st.ListThreads(ctx, 10)
	if err != nil || len(threads) != 1 || threads[0].ID != thr.ID {
		t.Fatalf("ListThreads unexpected: %+v err=%v", threads, err)
	}

	// Add message with telemetry.
	msg, err := st.AddMessage(ctx, Message{
		ThreadID:  thr.ID,
		Role:      "assistant",
		Lane:      LaneLocal,
		Model:     "qwen-7b",
		Content:   "I2C init ready",
		TTFTMs:    420,
		LatencyMs: 1850,
	})
	if err != nil {
		t.Fatalf("AddMessage: %v", err)
	}
	msgs, err := st.ListMessages(ctx, thr.ID, 10)
	if err != nil || len(msgs) != 1 || msgs[0].TTFTMs != 420 || msgs[0].LatencyMs != 1850 || msgs[0].ID != msg.ID {
		t.Fatalf("ListMessages telemetry mismatch: %+v err=%v", msgs, err)
	}

	// Handoff lifecycle & cascade delete on thread removal.
	h, err := st.CreateHandoff(ctx, thr.ID, LaneCloud, LaneLocal, "rate limited")
	if err != nil || h.Status != HandoffPending {
		t.Fatalf("CreateHandoff: %+v err=%v", h, err)
	}
	pending, err := st.PendingHandoff(ctx, thr.ID)
	if err != nil || pending == nil || pending.ID != h.ID {
		t.Fatalf("PendingHandoff: %+v err=%v", pending, err)
	}
	if err := st.ResolveHandoffs(ctx, thr.ID, HandoffTakenOver); err != nil {
		t.Fatalf("ResolveHandoffs: %v", err)
	}
	pendingAfter, _ := st.PendingHandoff(ctx, thr.ID)
	if pendingAfter != nil {
		t.Fatalf("expected nil pending handoff after resolve, got %+v", pendingAfter)
	}

	trn, err := st.SaveTournament(ctx, Tournament{ThreadID: thr.ID, Prompt: "p", CandidatesJSON: "[]"})
	if err != nil {
		t.Fatalf("SaveTournament: %v", err)
	}
	if err := st.DeleteThread(ctx, thr.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if _, err := st.GetThread(ctx, thr.ID); err == nil {
		t.Fatalf("expected error fetching deleted thread")
	}
	if _, err := st.GetTournament(ctx, trn.ID); err == nil {
		t.Fatalf("expected tournament deleted on DeleteThread")
	}
}

func TestStoreWALConcurrency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	thr, err := st.CreateThread(ctx, "Concurrent Bench", LaneLocal)
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if _, err := st.AddMessage(ctx, Message{
				ThreadID: thr.ID,
				Role:     "user",
				Lane:     LaneLocal,
				Content:  fmt.Sprintf("msg-%d", idx),
			}); err != nil {
				errCh <- err
			}
			if _, err := st.ListMessages(ctx, thr.ID, 50); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent sqlite error: %v", err)
	}
	msgs, _ := st.ListMessages(ctx, thr.ID, 50)
	if len(msgs) != workers {
		t.Fatalf("expected %d messages, got %d", workers, len(msgs))
	}
}

func TestFanOutPairHidesLaneBAndCascadeDeletes(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "fanout.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	a, b, err := st.CreateFanOutPair(ctx, "Go Ring Buffer")
	if err != nil {
		t.Fatalf("CreateFanOutPair: %v", err)
	}
	if a.PeerThreadID != b.ID || b.PeerThreadID != a.ID || a.Hidden || !b.Hidden {
		t.Fatalf("unexpected pair linkage: A=%+v B=%+v", a, b)
	}

	// ListThreads should return only Lane A (hidden Lane B omitted).
	list, err := st.ListThreads(ctx, 20)
	if err != nil || len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("expected only visible Lane A in ListThreads, got %+v err=%v", list, err)
	}

	// Deleting Lane A must cascade-delete hidden Lane B too.
	if err := st.DeleteThread(ctx, a.ID); err != nil {
		t.Fatalf("DeleteThread: %v", err)
	}
	if _, err := st.GetThread(ctx, b.ID); err == nil {
		t.Fatalf("expected hidden peer Lane B to be deleted with Lane A")
	}
}

func TestDeleteThreadRejectsEmptyIDAndSpecialCharsPath(t *testing.T) {
	ctx := context.Background()
	// Verify paths containing '#' and '%' open cleanly with WAL + foreign_keys.
	dbPath := filepath.Join(t.TempDir(), "dir#1%20", "ionmux.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open with special chars in path: %v", err)
	}
	defer st.Close()

	thr, err := st.CreateThread(ctx, "Keep Me", LaneLocal)
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := st.DeleteThread(ctx, ""); err == nil {
		t.Fatalf("expected DeleteThread(\"\") to return an error")
	}
	if _, err := st.GetThread(ctx, thr.ID); err != nil {
		t.Fatalf("DeleteThread(\"\") wiped existing standard thread: %v", err)
	}
}

func TestOpenLegacyDBWithRemovedNotesTables(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_v08.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open initial: %v", err)
	}
	// Simulate an existing v0.8.0 database that still has legacy notes/note_chunks tables.
	if _, err := st.db.Exec(`
		CREATE TABLE notes (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL DEFAULT '', key TEXT NOT NULL UNIQUE, title TEXT NOT NULL, content TEXT NOT NULL, rag_digest TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '', updated_at DATETIME NOT NULL);
		CREATE TABLE note_chunks (id INTEGER PRIMARY KEY AUTOINCREMENT, note_key TEXT NOT NULL, note_title TEXT NOT NULL, chunk_idx INTEGER NOT NULL, chunk_text TEXT NOT NULL);
	`); err != nil {
		t.Fatalf("seed legacy tables: %v", err)
	}
	thr, err := st.CreateThread(ctx, "Legacy Thread", LaneLocal)
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	_ = st.Close()

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen legacy DB failed: %v", err)
	}
	defer reopened.Close()
	if _, err := reopened.GetThread(ctx, thr.ID); err != nil {
		t.Fatalf("GetThread after legacy reopen: %v", err)
	}
	if err := reopened.DeleteThread(ctx, thr.ID); err != nil {
		t.Fatalf("DeleteThread on legacy DB: %v", err)
	}
}
