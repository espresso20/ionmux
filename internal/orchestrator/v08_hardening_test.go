package orchestrator

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/store"
)

type scriptedLocalProvider struct {
	model     string
	available atomic.Bool
	calls     atomic.Int32
	lastUser  string
	lastOpts  llm.ChatOptions
	failErr   error
	respText  string
}

func (p *scriptedLocalProvider) Name() string  { return "local" }
func (p *scriptedLocalProvider) Model() string { return p.model }
func (p *scriptedLocalProvider) Available(context.Context) bool {
	return p.available.Load()
}
func (p *scriptedLocalProvider) StreamChat(ctx context.Context, sys string, msgs []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	return p.StreamChatWithOptions(ctx, sys, msgs, llm.ChatOptions{}, onDelta)
}
func (p *scriptedLocalProvider) StreamChatWithOptions(_ context.Context, _ string, msgs []llm.ChatMessage, opts llm.ChatOptions, onDelta llm.StreamCallback) (llm.Result, error) {
	p.calls.Add(1)
	p.lastOpts = opts
	if len(msgs) > 0 {
		p.lastUser = msgs[len(msgs)-1].Content
	}
	if p.failErr != nil {
		return llm.Result{Model: p.model}, p.failErr
	}
	txt := p.respText
	if txt == "" {
		txt = "ok-from-" + p.model
	}
	if onDelta != nil {
		_ = onDelta(txt)
	}
	return llm.Result{Model: p.model, Content: txt, FinishReason: "stop"}, nil
}

func TestSecretScrubbingPrecisionAndErrorUnwrap(t *testing.T) {
	// Normal code identifiers must NOT be mangled by secret scrubbing.
	cleanCode := "func task-orchestrator-v2(disk-space-check string, flask-app int) { /* mask-bits */ }"
	out, n := scrubSecretsWithCount(cleanCode)
	if n != 0 || out != cleanCode {
		t.Fatalf("scrubSecretsWithCount mangled normal code: n=%d out=%q", n, out)
	}

	// Real provider keys, JWTs, DB URIs, and PEM private keys MUST be redacted.
	secretSample := "key=sk-proj-1234567890abcdefghijklmno\n" +
		"jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijklmnop\n" +
		"db=postgres://admin:SuperSecretPass@db.internal:5432/prod\n" +
		"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw\n-----END PRIVATE KEY-----\n"
	scrubbed, cnt := scrubSecretsWithCount(secretSample)
	if cnt < 4 {
		t.Fatalf("expected >=4 secrets scrubbed, got %d:\n%s", cnt, scrubbed)
	}
	for _, leaked := range []string{"sk-proj-", "SuperSecretPass", "MIIEvQIBADAN", "eyJhbGciOiJIUzI1NiJ9"} {
		if strings.Contains(scrubbed, leaked) {
			t.Fatalf("secret %q leaked after scrubbing:\n%s", leaked, scrubbed)
		}
	}

	// scrubProviderError must preserve errors.As(*llm.ProviderError) via Unwrap().
	orig := &llm.ProviderError{
		Provider:   "openai",
		Kind:       llm.ErrKindAuth,
		StatusCode: 401,
		Message:    "rejected Bearer sk-proj-1234567890abcdefghijklmno",
	}
	wrapped := scrubProviderError(orig)
	if strings.Contains(wrapped.Error(), "sk-proj-") {
		t.Fatalf("scrubProviderError leaked API key: %v", wrapped)
	}
	var pe *llm.ProviderError
	if !errors.As(wrapped, &pe) || pe.Kind != llm.ErrKindAuth || !llm.IsClientError(wrapped) {
		t.Fatalf("scrubProviderError broke errors.As/IsClientError: %v", wrapped)
	}
}

func TestValidationBoundsAndRemoteRedaction(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	local := &scriptedLocalProvider{model: "qwen-7b"}
	local.available.Store(true)
	remote := &scriptedLocalProvider{model: "remote-32b"}
	remote.available.Store(true)

	orch := New(st, nil, local)
	defer orch.Close()
	orch.AddExtraWorker("lan-32b", remote, []string{"code"}, 120)

	// 1. NaN / Inf / out-of-range temperature and negative MaxTokens rejected.
	nan := math.NaN()
	neg := -0.1
	high := 2.5
	for _, badTemp := range []*float64{&nan, &neg, &high} {
		if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "hi", Temperature: badTemp}); err == nil {
			t.Fatalf("expected invalid temperature %v rejected", *badTemp)
		}
	}
	if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "hi", MaxTokens: -5}); err == nil {
		t.Fatalf("expected negative max_tokens rejected")
	}

	// 2. Oversized inline prompt rejected with file_paths guidance (never silently pruned).
	hugePrompt := strings.Repeat("x", 300*1024)
	if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: hugePrompt}); err == nil || !strings.Contains(err.Error(), "file_paths") {
		t.Fatalf("expected oversized prompt rejected with file_paths hint, got %v", err)
	}

	// 3. MaxTokens clamped to profile ceiling before dispatch.
	if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "short", MaxTokens: 999999}); err != nil {
		t.Fatalf("AskLocal clamped MaxTokens failed: %v", err)
	}
	if local.lastOpts.MaxTokens > 16384 || local.lastOpts.MaxTokens <= 0 {
		t.Fatalf("expected clamped MaxTokens in (0, 16384], got %d", local.lastOpts.MaxTokens)
	}

	// 4. Remote worker pool automatically redacts secrets from prompt & attached file.
	tmpFile := filepath.Join(t.TempDir(), "snippet.txt")
	_ = os.WriteFile(tmpFile, []byte("token = sk-proj-9999999999abcdefghijklmnop\n"), 0o600)
	_, err = orch.AskLocal(context.Background(), LocalSubtaskRequest{
		Prompt:     "Inspect key ghp_1234567890abcdefghijklmnopqrstuvwxyz12",
		WorkerPool: "lan-32b",
		FilePaths:  []string{tmpFile},
	})
	if err != nil {
		t.Fatalf("remote AskLocal failed: %v", err)
	}
	if strings.Contains(remote.lastUser, "sk-proj-") || strings.Contains(remote.lastUser, "ghp_") {
		t.Fatalf("remote worker received unredacted secrets:\n%s", remote.lastUser)
	}

	// 5. Sensitive paths and fail-closed isRemoteEndpoint checks.
	cfg := config.Config{}
	for _, sensitive := range []string{
		"/work/prod.tfvars", "/work/auth.p8", "/work/vpn.ovpn",
		"/home/u/kubeconfig", "/home/u/.s3cfg", "/home/u/.m2/settings.xml",
	} {
		if !isBlockedSensitivePath(sensitive, cfg) {
			t.Fatalf("expected %q blocked as sensitive path", sensitive)
		}
	}
	if isRemoteEndpoint("http://127.0.0.2:8080/v1") || isRemoteEndpoint("http://[::ffff:127.0.0.1]:8080/v1") {
		t.Fatalf("expected loopback addresses treated as local")
	}
	if !isRemoteEndpoint("http://[malformed") || !isRemoteEndpoint("http://192.168.1.50:8000/v1") {
		t.Fatalf("expected malformed/LAN endpoints treated as remote (fail-closed)")
	}
}

func TestCircuitBreakerClient4xxExemptionAndBatchFailover(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	primary := &scriptedLocalProvider{model: "primary-7b"}
	primary.available.Store(true)
	backup := &scriptedLocalProvider{model: "backup-7b", respText: "saved-by-backup"}
	backup.available.Store(true)

	orch := New(st, nil, primary)
	defer orch.Close()
	orch.AddExtraWorker("lan-backup", backup, []string{"code"}, 90)

	// 1. Client 4xx errors MUST NEVER open the circuit breaker or trip AIMD error-brake.
	primary.failErr = &llm.ProviderError{Provider: "local", Kind: llm.ErrKindClient, StatusCode: 400, Message: "bad param"}
	for i := 0; i < 4; i++ {
		_, _ = orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "bad", WorkerPool: "code-7b-spec"})
	}
	if state := orch.poolCircuitState("code-7b-spec"); state != "closed" {
		t.Fatalf("client 400 opened circuit breaker: state=%s", state)
	}
	if brk := orch.SwarmGovernor().Snapshot().BrakeReason; brk == "error-brake" {
		t.Fatalf("client 400 tripped AIMD error-brake")
	}

	// 2. Three consecutive backend 500 errors MUST open the circuit breaker; 4th call fails fast.
	primary.calls.Store(0)
	primary.failErr = &llm.ProviderError{Provider: "local", Kind: llm.ErrKindServer, StatusCode: 500, Message: "OOM"}
	for i := 0; i < 3; i++ {
		_, _ = orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "boom", WorkerPool: "code-7b-spec"})
	}
	if state := orch.poolCircuitState("code-7b-spec"); state != "open" {
		t.Fatalf("expected circuit open after 3 backend 500s, got %s", state)
	}
	// UpdateSwarmPolicy MUST NOT tear down providers or reset the open circuit!
	guardOn := true
	if _, err := orch.UpdateSwarmPolicy(&guardOn, nil, nil); err != nil {
		t.Fatalf("UpdateSwarmPolicy: %v", err)
	}
	if state := orch.poolCircuitState("code-7b-spec"); state != "open" {
		t.Fatalf("UpdateSwarmPolicy unexpectedly reset circuit breaker: %s", state)
	}

	// 3. BatchLocal stateless failover: reset primary circuit so planner assigns primary,
	// primary fails with 500, runBatchItem automatically retries once on healthy lan-backup!
	orch.mu.Lock()
	orch.circuitForPoolLocked("code-7b-spec").recordSuccess()
	orch.mu.Unlock()
	primary.calls.Store(0)
	backup.calls.Store(0)
	rep := orch.BatchLocal(context.Background(), []BatchLocalTask{
		{ID: "t1", Tier: "code", Prompt: "write helper"},
	})
	if rep.Succeeded != 1 || rep.Failed != 0 || rep.Tasks[0].Content != "saved-by-backup" || rep.Tasks[0].WorkerPool != "lan-backup" {
		t.Fatalf("expected BatchLocal single-retry failover to lan-backup, got %+v", rep)
	}

	// 4. All pools offline -> BatchLocal fast-fails cleanly with zero backend calls.
	primary.available.Store(false)
	backup.available.Store(false)
	orch.mu.Lock()
	orch.primaryChecked = orch.primaryChecked.Add(-10 * 60 * 1e9)
	for _, ew := range orch.extraWorkers {
		ew.checked = ew.checked.Add(-10 * 60 * 1e9)
	}
	orch.mu.Unlock()
	primary.calls.Store(0)
	backup.calls.Store(0)
	downRep := orch.BatchLocal(context.Background(), []BatchLocalTask{
		{ID: "t1", Tier: "code", Prompt: "a"},
		{ID: "t2", Tier: "code", Prompt: "b"},
	})
	if downRep.Failed != 2 || primary.calls.Load() != 0 || backup.calls.Load() != 0 {
		t.Fatalf("expected fast-fail when all pools down, got %+v calls=(%d,%d)", downRep, primary.calls.Load(), backup.calls.Load())
	}
}

type slowAvailProvider struct {
	scriptedLocalProvider
	delay time.Duration
}

func (p *slowAvailProvider) Available(ctx context.Context) bool {
	select {
	case <-time.After(p.delay):
		return p.available.Load()
	case <-ctx.Done():
		return false
	}
}

func TestMultiFileCompressBudgetCircuitBurstAndSingleflightDetachedProbe(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Multi-file CompressFiles must divide budget fairly and keep CleanContent <= maxBytes.
	tmpDir := t.TempDir()
	f1 := filepath.Join(tmpDir, "a.txt")
	f2 := filepath.Join(tmpDir, "b.txt")
	_ = os.WriteFile(f1, []byte(strings.Repeat("alpha info line 1234567890\n", 800)), 0o600)
	_ = os.WriteFile(f2, []byte(strings.Repeat("beta info line 9876543210\n", 800)), 0o600)

	orch := New(st, nil, &scriptedLocalProvider{model: "qwen-7b"})
	defer orch.Close()
	comp, err := orch.CompressFiles(context.Background(), []string{f1, f2}, "check errors", 8192)
	if err != nil {
		t.Fatalf("multi-file CompressFiles failed: %v", err)
	}
	if len(comp.FilesLoaded) != 2 {
		t.Fatalf("expected both files loaded, got %v", comp.FilesLoaded)
	}
	if len(comp.Content) > 8192 || comp.BytesLoaded > 8192 {
		t.Fatalf("multi-file CompressFiles exceeded max_bytes=8192: len=%d bytes_loaded=%d", len(comp.Content), comp.BytesLoaded)
	}

	// 2. Circuit breaker must NOT escalate backoffStep on a single concurrent burst,
	// and stale non-probe failures must NOT abort a half-open probe.
	var cb poolCircuit
	now := time.Now()
	srvErr := &llm.ProviderError{Provider: "local", Kind: llm.ErrKindServer, StatusCode: 500, Message: "boom"}
	for i := 0; i < 6; i++ {
		cb.recordFailure(now, false, srvErr)
	}
	if cb.state != cbOpen || cb.backoffStep != 1 {
		t.Fatalf("single burst escalated backoffStep: state=%v step=%d", cb.state, cb.backoffStep)
	}
	// Advance past 5s backoff -> admit 1 half-open probe.
	after := now.Add(6 * time.Second)
	allowed, isProbe := cb.allow(after)
	if !allowed || !isProbe || cb.state != cbHalfOpen {
		t.Fatalf("expected half-open probe allowed, got allowed=%v isProbe=%v state=%v", allowed, isProbe, cb.state)
	}
	// Stale pre-open non-probe failure arrives while probe is in flight -> MUST be ignored!
	cb.recordFailure(after, false, srvErr)
	if cb.state != cbHalfOpen || !cb.halfOpenInFlight {
		t.Fatalf("stale non-probe failure aborted half-open probe: state=%v inFlight=%v", cb.state, cb.halfOpenInFlight)
	}

	// 3. Singleflight liveness probe uses detached context so Caller 1 cancellation
	// never poisons Caller 2's live check.
	slow := &slowAvailProvider{delay: 40 * time.Millisecond}
	slow.model = "qwen-7b"
	slow.available.Store(true)
	orch2 := New(st, nil, slow)
	defer orch2.Close()

	c1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var got2 bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = orch2.primaryWorkerAliveTTL(c1, 5*time.Second)
	}()
	time.Sleep(10 * time.Millisecond)
	go func() {
		defer wg.Done()
		got2 = orch2.primaryWorkerAliveTTL(context.Background(), 5*time.Second)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel1()
	wg.Wait()
	if !got2 {
		t.Fatalf("Caller 1 cancellation poisoned singleflight liveness result for Caller 2")
	}
}
