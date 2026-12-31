package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/espresso20/ionmux/internal/config"
	"github.com/espresso20/ionmux/internal/llm"
	"github.com/espresso20/ionmux/internal/store"
)

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ionmux-orch-test-*")
	if err != nil {
		_, _ = os.Stderr.WriteString("TestMain MkdirTemp: " + err.Error() + "\n")
		os.Exit(1)
	}
	_ = os.Setenv("HOME", tmp)
	_ = os.Setenv("USERPROFILE", tmp)
	_ = os.Setenv("APPDATA", tmp)
	_ = os.Setenv("IONMUX_KEYSTORE", "off")
	_ = os.Setenv("IONMUX_EVENT_LOG", filepath.Join(tmp, "events.log"))
	_ = os.Setenv("IONMUX_MODEL_CACHE", filepath.Join(tmp, "model_cache.json"))
	_ = os.Setenv("IONMUX_AGENT_MD", filepath.Join(tmp, "AGENT.md"))
	_ = os.Setenv("IONMUX_CONFIG_PATH", filepath.Join(tmp, "config.json"))
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

type stubProvider struct {
	name      string
	model     string
	available bool
	result    llm.Result
	err       error
	lastSys   string
	lastMsgs  []llm.ChatMessage
}

func (s *stubProvider) Name() string                   { return s.name }
func (s *stubProvider) Model() string                  { return s.model }
func (s *stubProvider) Available(context.Context) bool { return s.available }
func (s *stubProvider) StreamChat(_ context.Context, sys string, msgs []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	s.lastSys = sys
	s.lastMsgs = msgs
	if s.err != nil {
		return s.result, s.err
	}
	if !s.result.Blocked && onDelta != nil && s.result.Content != "" {
		_ = onDelta(s.result.Content)
	}
	return s.result, nil
}

func TestCloudBlockTriggersHITLAndLocalTakeoverPreservesContext(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{
		name:      "cloud",
		model:     "gemini-2.5-flash",
		available: true,
		result: llm.Result{
			Model:       "gemini-2.5-flash",
			Blocked:     true,
			BlockReason: "Gemini halted response: SAFETY",
		},
	}
	local := &stubProvider{
		name:      "local",
		model:     "qwen-14b-mlx",
		available: true,
		result: llm.Result{
			Model:   "qwen-14b-mlx",
			Content: "Connect USB-TTL RX to GPIO43 and TX to GPIO44 at 115200 baud.",
		},
	}

	orch := New(st, cloud, local)
	defer orch.Close()
	thread, err := st.CreateThread(ctx, "ESP32 Bench", store.LaneCloud)
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}

	// 1. Cloud lane returns a block -> HITL handoff should be queued automatically.
	out, err := orch.Send(ctx, thread.ID, "", "Help me hook up UART0 on this board", nil)
	if err != nil {
		t.Fatalf("cloud send failed: %v", err)
	}
	if !out.HITLTriggered || out.Handoff == nil {
		t.Fatalf("expected HITLTriggered=true with pending handoff")
	}

	pending, err := st.PendingHandoff(ctx, thread.ID)
	if err != nil || pending == nil {
		t.Fatalf("expected pending handoff in sqlite")
	}

	// 2. Human clicks "Take Over Locally" -> lane switches to local and handoff resolves.
	if err := orch.TakeOverLocal(ctx, thread.ID); err != nil {
		t.Fatalf("take over local: %v", err)
	}

	var streamed strings.Builder
	localOut, err := orch.Send(ctx, thread.ID, "", "Which pins do I wire for 115200 baud?", func(d string) error {
		streamed.WriteString(d)
		return nil
	})
	if err != nil {
		t.Fatalf("local send failed: %v", err)
	}
	if localOut.Lane != store.LaneLocal {
		t.Fatalf("expected local lane, got %s", localOut.Lane)
	}
	if len(local.lastMsgs) != 2 {
		t.Fatalf("expected both prior and new user messages preserved, got %d", len(local.lastMsgs))
	}
	if !strings.Contains(streamed.String(), "GPIO43") {
		t.Fatalf("expected streamed local response, got %q", streamed.String())
	}
}

func TestAskLocalDirectPreservesThreadHistory(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{name: "cloud", model: "gemini", available: true}
	local := &stubProvider{
		name:      "local",
		model:     "qwen-7b-mlx",
		available: true,
		result:    llm.Result{Model: "qwen-7b-mlx", Content: "Read register 0xD0."},
	}
	orch := New(st, cloud, local)
	defer orch.Close()

	thread, err := st.CreateThread(ctx, "Bench", store.LaneLocal)
	if err != nil {
		t.Fatalf("create thread: %v", err)
	}

	if _, err := orch.AskLocalDirect(ctx, thread.ID, "Init BME280 I2C"); err != nil {
		t.Fatalf("first ask local: %v", err)
	}
	if _, err := orch.AskLocalDirect(ctx, thread.ID, "Which register did you read?"); err != nil {
		t.Fatalf("second ask local: %v", err)
	}
	// History should include: turn 1 user, turn 1 assistant, turn 2 user = 3 messages.
	if len(local.lastMsgs) != 3 {
		t.Fatalf("expected 3 messages in local history, got %d", len(local.lastMsgs))
	}
}

type arenaStubProvider struct {
	modelsSeen []string
}

func (a *arenaStubProvider) Name() string                   { return "local" }
func (a *arenaStubProvider) Model() string                  { return "model-a" }
func (a *arenaStubProvider) Available(context.Context) bool { return true }
func (a *arenaStubProvider) StreamChat(ctx context.Context, sys string, msgs []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	return a.StreamChatWithOptions(ctx, sys, msgs, llm.ChatOptions{Model: "model-a"}, onDelta)
}
func (a *arenaStubProvider) StreamChatWithOptions(_ context.Context, _ string, _ []llm.ChatMessage, opts llm.ChatOptions, onDelta llm.StreamCallback) (llm.Result, error) {
	a.modelsSeen = append(a.modelsSeen, opts.Model)
	content := "solution from " + opts.Model
	if opts.Model == "judge-m" {
		content = "WINNER: model-b — cleaner edge-case handling."
	}
	if onDelta != nil {
		_ = onDelta(content)
	}
	return llm.Result{Model: opts.Model, Content: content, FinishReason: "stop"}, nil
}

func TestCompeteLocalRubricAndAdoptWinner(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{name: "cloud", model: "gemini", available: true}
	arena := &arenaStubProvider{}
	orch := New(st, cloud, arena)
	defer orch.Close()

	thr, err := st.CreateThread(ctx, "Arena Test", store.LaneLocal)
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	res, err := orch.CompeteLocal(ctx, CompeteRequest{
		ThreadID:   thr.ID,
		Prompt:     "Write a ring buffer in Go",
		Models:     []string{"model-a", "model-b"},
		JudgeModel: "judge-m",
	})
	if err != nil {
		t.Fatalf("CompeteLocal: %v", err)
	}
	if len(res.Candidates) != 2 || res.Status != "pending_hitl" {
		t.Fatalf("unexpected CompeteResult: %+v", res)
	}
	if !strings.Contains(res.JudgeVerdict, "WINNER: model-b") {
		t.Fatalf("expected judge verdict, got %q", res.JudgeVerdict)
	}
	if len(arena.modelsSeen) != 3 {
		t.Fatalf("expected 3 sequential model calls (a, b, judge), got %v", arena.modelsSeen)
	}

	if err := orch.AdoptTournamentWinner(ctx, res.TournamentID, "model-b"); err != nil {
		t.Fatalf("AdoptTournamentWinner: %v", err)
	}
	msgs, _ := st.ListMessages(ctx, thr.ID, 10)
	if len(msgs) != 2 || !strings.Contains(msgs[1].Model, "model-b (Fan-Out Selected)") {
		t.Fatalf("expected adopted winner appended to thread, got %+v", msgs)
	}
}

func TestBroadcastSenderPersistedAsOrchestratorLane(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{name: "cloud", model: "gemini", available: true}
	local := &stubProvider{
		name:      "local",
		model:     "deepseek-7b",
		available: true,
		result:    llm.Result{Model: "deepseek-7b", Content: "exec.Command example"},
	}
	orch := New(st, cloud, local)
	defer orch.Close()

	thr, _ := st.CreateThread(ctx, "Go Exec Commands", store.LaneLocal)
	_, err = orch.SendWithOptions(ctx, thr.ID, store.LaneLocal, "", "Broadcast (A+B)", "create a small code block for go chain commands", nil)
	if err != nil {
		t.Fatalf("SendWithOptions: %v", err)
	}

	msgs, _ := st.ListMessages(ctx, thr.ID, 10)
	if len(msgs) < 1 || msgs[0].Model != "Broadcast (A+B)" || msgs[0].Lane != "orchestrator" {
		t.Fatalf("expected Broadcast (A+B) orchestrator sender persisted, got %+v", msgs[0])
	}
}

func TestFanOutPeerRetryRecoversInterruptedLaneB(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{name: "cloud", model: "gemini", available: true}
	local := &stubProvider{
		name:      "local",
		model:     "deepseek-7b",
		available: true,
		result:    llm.Result{Model: "deepseek-7b", Content: "recovered response from Lane B"},
	}
	orch := New(st, cloud, local)
	defer orch.Close()

	thrA, thrB, err := st.CreateFanOutPair(ctx, "Interrupted Code Diff")
	if err != nil {
		t.Fatalf("CreateFanOutPair: %v", err)
	}

	// Simulate broadcast interrupted during Lane A: Lane A has the prompt, Lane B has 0 messages.
	if _, err := orch.SendWithOptions(ctx, thrA.ID, store.LaneLocal, "", "Broadcast (A+B)", "fetch and parse html from url", nil); err != nil {
		t.Fatalf("Lane A send: %v", err)
	}

	// Retry on empty Lane B should automatically recover the prompt from its peer Lane A.
	outB, err := orch.SendAdvanced(ctx, SendRequest{
		ThreadID:     thrB.ID,
		LaneOverride: store.LaneLocal,
		Retry:        true,
	}, nil)
	if err != nil {
		t.Fatalf("Lane B peer recovery retry failed: %v", err)
	}
	if outB.AssistantMsg == nil || outB.AssistantMsg.Content != "recovered response from Lane B" {
		t.Fatalf("unexpected Lane B output: %+v", outB)
	}
	msgsB, _ := st.ListMessages(ctx, thrB.ID, 10)
	if len(msgsB) != 2 || msgsB[0].Content != "fetch and parse html from url" || msgsB[0].Model != "Broadcast (A+B)" {
		t.Fatalf("expected Lane B to recover broadcast prompt from Lane A, got %+v", msgsB)
	}
}

func TestAgentMDInjectionRespectsLocalScope(t *testing.T) {
	ctx := context.Background()
	t.Setenv("IONMUX_AGENT_MD", t.TempDir()+"/AGENT.md")

	if _, err := WriteAgentMD(DefaultAgentMD + "\nCUSTOM_AGENT_RULE_XYZ\n"); err != nil {
		t.Fatalf("WriteAgentMD: %v", err)
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{
		name:      "cloud",
		model:     "gemini",
		available: true,
		result:    llm.Result{Model: "gemini", Content: "Cloud summary"},
	}
	local := &stubProvider{
		name:      "local",
		model:     "qwen-7b",
		available: true,
		result:    llm.Result{Model: "qwen-7b", Content: "Local answer"},
	}
	orch := New(st, cloud, local)
	defer orch.Close()

	thr, _ := st.CreateThread(ctx, "Agent Scope Test", store.LaneLocal)
	if _, err := orch.Send(ctx, thr.ID, store.LaneLocal, "Write a helper", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !strings.Contains(local.lastSys, "CUSTOM_AGENT_RULE_XYZ") {
		t.Fatalf("expected AGENT.md injected into local system prompt, got: %s", local.lastSys)
	}

	// Under default scope="local", Cloud lane must NOT receive ~/.ionmux/AGENT.md.
	if _, err := orch.Send(ctx, thr.ID, store.LaneCloud, "Summarize webpage", nil); err != nil {
		t.Fatalf("cloud Send: %v", err)
	}
	if strings.Contains(cloud.lastSys, "CUSTOM_AGENT_RULE_XYZ") {
		t.Fatalf("expected AGENT.md omitted on Cloud lane under scope=local, got: %s", cloud.lastSys)
	}
}

func TestPrefixStableKVCachingAndBatchLocalTierRouting(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cloud := &stubProvider{name: "cloud", model: "gemini", available: true}
	codeWorker := &stubProvider{
		name:      "local-code",
		model:     "Qwen2.5-Coder-7B-Instruct-4bit",
		available: true,
		result:    llm.Result{Model: "Qwen2.5-Coder-7B-Instruct-4bit", Content: "func Code() {}"},
	}
	fastWorker := &stubProvider{
		name:      "local-fast",
		model:     "Qwen2.5-Coder-3B-Instruct-4bit",
		available: true,
		result:    llm.Result{Model: "Qwen2.5-Coder-3B-Instruct-4bit", Content: "fast summary"},
	}
	orch := New(st, cloud, codeWorker)
	defer orch.Close()
	orch.SetLocalFastProvider(fastWorker)

	// 1. Prefix-stable KV caching: static system prompt remains byte-identical across turns.
	thr, _ := st.CreateThread(ctx, "Prefix Check", store.LaneLocal)
	if _, err := orch.Send(ctx, thr.ID, store.LaneLocal, "first turn", nil); err != nil {
		t.Fatalf("Send 1: %v", err)
	}
	sys1 := codeWorker.lastSys
	if _, err := orch.Send(ctx, thr.ID, store.LaneLocal, "second turn", nil); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	if codeWorker.lastSys != sys1 {
		t.Fatalf("static system prompt mutated between turns (busts KV cache)")
	}

	// 2. BatchLocal parallel fan-out routes tier=fast -> fastWorker and tier=code -> codeWorker.
	rep := orch.BatchLocal(ctx, []BatchLocalTask{
		{ID: "sum-1", Tier: "fast", Prompt: "summarize log"},
		{ID: "fn-1", Tier: "code", Prompt: "write ring buffer"},
	})
	if rep.Succeeded != 2 || rep.Failed != 0 {
		t.Fatalf("expected 2 succeeded, got %+v", rep)
	}
	if rep.Tasks[0].WorkerPool != "fast-3b-batch" || rep.Tasks[0].Content != "fast summary" {
		t.Fatalf("expected fast task routed to fast-3b-batch, got %+v", rep.Tasks[0])
	}
	if rep.Tasks[1].WorkerPool != "code-7b-spec" || rep.Tasks[1].Content != "func Code() {}" {
		t.Fatalf("expected code task routed to code-7b-spec, got %+v", rep.Tasks[1])
	}
	if rep.TotalEstCloudTokensSaved <= 0 {
		t.Fatalf("expected positive EstCloudTokensSaved, got %d", rep.TotalEstCloudTokensSaved)
	}
}

func TestLocalAPIKeyNotForwardedToDistinctFastEndpoint(t *testing.T) {
	var seenAuth atomic.Value
	seenAuth.Store("")
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"fast-3b"}]}`))
	}))
	defer fastSrv.Close()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.Config{
		LocalBaseURL:     "http://127.0.0.1:8080/v1",
		LocalAPIKey:      "super-secret-primary-bearer",
		LocalModel:       "qwen-7b",
		LocalFastBaseURL: fastSrv.URL + "/v1",
		LocalFastModel:   "fast-3b",
	}
	orch := NewFromConfig(st, cfg)
	defer orch.Close()

	alive, _ := orch.fastWorkerStatus(context.Background())
	if !alive {
		t.Fatalf("expected fast worker reachable")
	}
	if got := seenAuth.Load().(string); got != "" {
		t.Fatalf("primary LocalAPIKey leaked to distinct LocalFastBaseURL: Authorization=%q", got)
	}
}

func TestSingleGPUZeroExtraAvailableProbesAndConcurrentConfigRace(t *testing.T) {
	var availCalls atomic.Int32
	primary := &probeCountingProvider{availCalls: &availCalls}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := New(st, &stubProvider{name: "cloud", model: "gemini"}, primary)
	defer orch.Close()

	for i := 0; i < 3; i++ {
		if _, err := orch.AskLocal(context.Background(), LocalSubtaskRequest{Prompt: "hello"}); err != nil {
			t.Fatalf("AskLocal: %v", err)
		}
	}
	if got := availCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Available() probes on single-GPU setup, got %d", got)
	}

	// Concurrent Config() reads + UpdateConfig() mutations must be race-free under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				c := orch.Config()
				_ = len(c.AllowedRoots)
				_ = len(c.LocalWorkers)
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = orch.UpdateConfig(func(c *config.Config) error {
				c.AllowedRoots = []string{t.TempDir()}
				c.LocalWorkers = []config.LocalWorkerConfig{
					{ID: "w1", BaseURL: "http://127.0.0.1:9001/v1/", AllowedTiers: []string{"code"}},
				}
				return nil
			})
		}(i)
	}
	wg.Wait()
}

type probeCountingProvider struct {
	availCalls *atomic.Int32
}

func (p *probeCountingProvider) Name() string  { return "local" }
func (p *probeCountingProvider) Model() string { return "qwen-7b" }
func (p *probeCountingProvider) Available(context.Context) bool {
	p.availCalls.Add(1)
	return true
}
func (p *probeCountingProvider) StreamChat(_ context.Context, _ string, _ []llm.ChatMessage, onDelta llm.StreamCallback) (llm.Result, error) {
	if onDelta != nil {
		_ = onDelta("ok")
	}
	return llm.Result{Model: "qwen-7b", Content: "ok"}, nil
}

func TestSensitiveDenylistIncludesKeyringsGitConfigEnvrc(t *testing.T) {
	tmp := t.TempDir()
	cases := []string{
		filepath.Join(tmp, ".local", "share", "keyrings", "login.keyring"),
		filepath.Join(tmp, "repo", ".git", "config"),
		filepath.Join(tmp, "repo", ".envrc"),
		filepath.Join(tmp, ".config", "op", "config"),
		filepath.Join(tmp, ".password-store", "work.gpg"),
		filepath.Join(tmp, ".cargo", "credentials.toml"),
		filepath.Join(tmp, "credentials.tfrc.json"),
	}
	for _, p := range cases {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("secret=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := validateLocalFilePath(p, config.Config{}); err == nil {
			t.Fatalf("expected sensitive path %s to be blocked", p)
		}
	}
}
