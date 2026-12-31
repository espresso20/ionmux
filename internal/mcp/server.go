package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/espresso20/ionmux/internal/orchestrator"
)

const (
	maxConcurrentMCPCalls = 32
	maxMCPLineBytes       = 4 * 1024 * 1024 // 4 MiB JSON-RPC frame cap
)

// Server implements a concurrent stdio JSON-RPC 2.0 MCP server so IDEs and CLI
// agents can orchestrate ionmux threads, local GPU calls, file compression, and HITL handoffs.
type Server struct {
	orch    *orchestrator.Orchestrator
	version string

	reqSeq     atomic.Uint64
	inFlightMu sync.Mutex
	inFlight   map[string]map[uint64]context.CancelFunc
}

func NewServer(orch *orchestrator.Orchestrator) *Server {
	return &Server{
		orch:     orch,
		version:  "dev",
		inFlight: make(map[string]map[uint64]context.CancelFunc),
	}
}

// SetVersion stamps the version reported in MCP initialize serverInfo.
func (s *Server) SetVersion(v string) {
	if strings.TrimSpace(v) != "" {
		s.version = strings.TrimSpace(v)
	}
}

type rpcRequest struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method"`
	Params  json.RawMessage  `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id"`
	Result  any              `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

var nullID = json.RawMessage("null")

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func canonicalJSONID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, trimmed); err != nil {
		return string(trimmed)
	}
	return buf.String()
}

// readBoundedLine reads one newline-delimited JSON-RPC frame up to maxBytes.
// When a frame exceeds maxBytes, it drains the remainder of that line safely
// and reports tooLarge=true instead of crashing the stdio server loop.
func readBoundedLine(br *bufio.Reader, maxBytes int) (line string, tooLarge bool, eof bool, err error) {
	var buf bytes.Buffer
	oversized := false
	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 && !oversized {
			if buf.Len()+len(frag) > maxBytes {
				oversized = true
				buf.Reset()
			} else {
				buf.Write(frag)
			}
		}
		if rerr == nil {
			if oversized {
				return "", true, false, nil
			}
			return strings.TrimRight(buf.String(), "\r\n"), false, false, nil
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if oversized {
				return "", true, false, nil
			}
			if buf.Len() > 0 {
				return strings.TrimRight(buf.String(), "\r\n"), false, false, nil
			}
			return "", false, true, nil
		}
		return "", false, false, rerr
	}
}

func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 64*1024)
	enc := json.NewEncoder(w)
	var writeMu sync.Mutex
	var wg sync.WaitGroup
	callSem := make(chan struct{}, maxConcurrentMCPCalls)

	// On clean stdin EOF, drain in-flight requests before cancelling; on ctx cancel
	// (SIGINT/SIGTERM) or stdout write error, cancel immediately so swarms abort.
	serveCtx, serveCancel := context.WithCancel(ctx)
	cleanEOF := false
	defer func() {
		if !cleanEOF {
			serveCancel()
		}
		wg.Wait()
		serveCancel()
	}()

	writeResp := func(resp rpcResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		err := enc.Encode(resp)
		if err != nil {
			// Broken stdout pipe -> abort any in-flight local GPU work immediately.
			serveCancel()
		}
		return err
	}

	type scanItem struct {
		line     string
		tooLarge bool
		err      error
		eof      bool
	}
	lineCh := make(chan scanItem, 16)
	go func() {
		defer close(lineCh)
		for {
			line, tooLarge, eof, err := readBoundedLine(br, maxMCPLineBytes)
			if err != nil {
				select {
				case lineCh <- scanItem{err: err}:
				case <-serveCtx.Done():
				}
				return
			}
			if eof {
				select {
				case lineCh <- scanItem{eof: true}:
				case <-serveCtx.Done():
				}
				return
			}
			select {
			case lineCh <- scanItem{line: line, tooLarge: tooLarge}:
			case <-serveCtx.Done():
				return
			}
		}
	}()

	for {
		select {
		case <-serveCtx.Done():
			return nil
		case item, ok := <-lineCh:
			if !ok || item.eof {
				cleanEOF = true
				return nil
			}
			if item.err != nil {
				return item.err
			}
			if item.tooLarge {
				if werr := writeResp(rpcResponse{
					JSONRPC: "2.0",
					ID:      &nullID,
					Error:   &rpcError{Code: -32600, Message: "request exceeds 4 MiB frame limit"},
				}); werr != nil {
					return werr
				}
				continue
			}
			line := strings.TrimSpace(item.line)
			if line == "" {
				continue
			}
			var req rpcRequest
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				if werr := writeResp(rpcResponse{
					JSONRPC: "2.0",
					ID:      &nullID,
					Error:   &rpcError{Code: -32700, Message: "parse error"},
				}); werr != nil {
					return werr
				}
				continue
			}

			// Handle MCP cancellation notifications so long-running local calls abort cleanly.
			if req.ID == nil {
				if req.Method == "notifications/cancelled" {
					var p struct {
						RequestID json.RawMessage `json:"requestId"`
					}
					if json.Unmarshal(req.Params, &p) == nil && len(p.RequestID) > 0 {
						s.cancelRequest(canonicalJSONID(p.RequestID))
					}
				}
				continue
			}

			// Handle lightweight control methods synchronously; dispatch tools/call concurrently
			// with non-blocking semaphore admission so ping keepalives and notifications/cancelled
			// are never starved or deadlocked behind 32 in-flight local calls.
			if req.Method == "tools/call" {
				reqCopy := req
				select {
				case callSem <- struct{}{}:
				default:
					if werr := writeResp(errResp(reqCopy.ID, -32000, "server busy: max concurrent tool calls reached")); werr != nil {
						return werr
					}
					continue
				}
				idKey := canonicalJSONID(*reqCopy.ID)
				callCtx, cancel := context.WithCancel(serveCtx)
				tok := s.registerRequest(idKey, cancel)
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer func() { <-callSem }()
					defer s.unregisterRequest(idKey, tok, cancel)
					resp := s.handle(callCtx, reqCopy)
					_ = writeResp(resp)
				}()
				continue
			}

			resp := s.handle(serveCtx, req)
			if err := writeResp(resp); err != nil {
				return err
			}
		}
	}
}

func (s *Server) registerRequest(id string, cancel context.CancelFunc) uint64 {
	tok := s.reqSeq.Add(1)
	s.inFlightMu.Lock()
	if s.inFlight == nil {
		s.inFlight = make(map[string]map[uint64]context.CancelFunc)
	}
	if s.inFlight[id] == nil {
		s.inFlight[id] = make(map[uint64]context.CancelFunc)
	}
	s.inFlight[id][tok] = cancel
	s.inFlightMu.Unlock()
	return tok
}

func (s *Server) unregisterRequest(id string, tok uint64, cancel context.CancelFunc) {
	cancel()
	s.inFlightMu.Lock()
	if m, ok := s.inFlight[id]; ok {
		delete(m, tok)
		if len(m) == 0 {
			delete(s.inFlight, id)
		}
	}
	s.inFlightMu.Unlock()
}

func (s *Server) cancelRequest(id string) {
	s.inFlightMu.Lock()
	var cancels []context.CancelFunc
	for _, fn := range s.inFlight[id] {
		if fn != nil {
			cancels = append(cancels, fn)
		}
	}
	s.inFlightMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (s *Server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "ping":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}
	case "initialize":
		ver := s.version
		if ver == "" {
			ver = "dev"
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "ionmux",
					"version": ver,
				},
			},
		}
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": toolDefinitions(),
			},
		}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return errResp(req.ID, -32602, "invalid params: "+err.Error())
		}
		out, err := s.callTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
				},
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": out}},
			},
		}
	default:
		return errResp(req.ID, -32601, "method not found: "+req.Method)
	}
}

func errResp(id *json.RawMessage, code int, msg string) rpcResponse {
	if id == nil {
		id = &nullID
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	}
}
