// Package mcp runs the public listener. It serves a stateless, JSON-only
// MCP Streamable HTTP endpoint at /mcp behind the MCP key and, when
// enabled, the management page and API behind the admin key.
package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/redact"
)

// Backend returns only model-safe DTOs, never management responses.
type Backend interface {
	CallTool(context.Context, string, map[string]string) (any, error)
}

// State describes /mcp on the listener without its key. Enabled reports
// mcp_enabled; Error is an empty MCP key or, while /mcp is enabled, the
// listener's error.
type State struct {
	Enabled bool   `json:"enabled"`
	Listen  string `json:"listen"`
	Running bool   `json:"running"`
	Error   string `json:"error"`
	Path    string `json:"path"`
}

// Public describes the listener as a whole. Web and MCP report what it
// serves at the moment: the page and API, and /mcp.
type Public struct {
	Listen  string `json:"listen"`
	Running bool   `json:"running"`
	Error   string `json:"error"`
	Web     bool   `json:"web"`
	MCP     bool   `json:"mcp"`
}

// Config configures the public listener. The listener runs while /mcp or
// the page is served.
type Config struct {
	Listen string
	// MCPEnabled serves /mcp behind MCPKey; an empty key keeps it off.
	MCPEnabled bool
	MCPKey     string
	// WebEnabled serves the handler given to SetWeb behind AdminKey; an
	// empty key keeps it off.
	WebEnabled bool
	AdminKey   string
	// Refused, when not empty, is why the configuration may not open the
	// listener: it serves neither part, and Public and State report
	// Refused as their error.
	Refused string
}

const errMCPKeyEmpty = "MCP key is empty"

// writeTimeout is the WriteTimeout of the listener, which net/http counts
// from the end of the request header. A batch ends batchWriteTime before
// it, so that its answer can still be written.
const (
	writeTimeout   = 190 * time.Second
	batchWriteTime = 5 * time.Second
)

// drainTimeout bounds how long a listener that Configure replaces serves
// the requests it has already read. Tests shorten it.
var drainTimeout = 5 * time.Second

// handlerWait bounds how long Close waits for the handlers it cancelled. A
// handler that ignores its context, such as one waiting on the disk,
// would otherwise hold up the exit. Tests shorten it.
var handlerWait = 5 * time.Second

// Server owns the listener and all HTTP handler lifetimes.
type Server struct {
	mu         sync.Mutex
	backend    Backend
	version    string
	state      State  // Error unused; see State
	listenErr  string // bind or serve error of the listener
	refused    string // Config.Refused
	key        string // MCP key; empty while /mcp is off
	adminKey   string // empty while the page is off
	web        http.Handler
	http       *http.Server
	done       chan struct{}
	handlers   sync.WaitGroup
	serves     sync.WaitGroup
	drains     sync.WaitGroup // replaced listeners still serving; see drainLocked
	stopCh     chan struct{}  // closed by Close; ends the drains
	stopped    bool
	retry      *time.Timer
	retries    sync.WaitGroup
	generation uint64

	requests       map[context.Context]admitted
	toolSlots      chan struct{}
	queryTimeout   time.Duration
	refreshTimeout time.Duration
	batchTimeout   time.Duration // of a whole batch, reading the request included
}

func New(backend Backend, version string) *Server {
	return &Server{
		backend: backend, version: version,
		state:          State{Listen: "127.0.0.1:8318", Path: "/mcp"},
		stopCh:         make(chan struct{}),
		requests:       make(map[context.Context]admitted),
		toolSlots:      make(chan struct{}, 4),
		queryTimeout:   10 * time.Second,
		refreshTimeout: 180 * time.Second,
		batchTimeout:   writeTimeout - batchWriteTime,
	}
}

// admitted is a request in progress: its cancel function and whether it
// was admitted with the MCP key.
type admitted struct {
	cancel context.CancelFunc
	mcp    bool
}

// State returns the state of /mcp, the mcp object of the status API.
func (s *Server) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	switch {
	case state.Enabled && s.refused != "":
		state.Error = s.refused
	case state.Enabled && s.key == "":
		state.Error = errMCPKeyEmpty
	case state.Enabled:
		state.Error = s.listenErr
	}
	state.Error = redact.Text(state.Error)
	return state
}

// Public returns the state of the listener, the public object of the
// status API.
func (s *Server) Public() Public {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.state.Running
	err := s.listenErr
	if s.refused != "" {
		err = s.refused
	}
	return Public{
		Listen: s.state.Listen, Running: running, Error: redact.Text(err),
		Web: running && s.adminKey != "" && s.web != nil,
		MCP: running && s.key != "",
	}
}

// SetWeb sets the handler of the page and API, served behind the admin key.
// Call it before Configure.
func (s *Server) SetWeb(h http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.web = h
}

// Configure closes the old listener before binding the replacement. A failed
// bind is retried every two seconds, so that the listener comes up once an
// older process that still holds the address has exited. The old listener
// stops accepting connections at once and keeps serving the page and API
// requests it has read for up to drainTimeout, in the background: one of
// them may be the PATCH /api/config that moved the listener, waiting for
// Configure to return.
//
// The listener is kept while it runs on the same address and still serves
// /mcp or the page: changing a key or turning one of the two on or off
// takes effect for the next request. Reverse proxies and MCP clients reuse
// keep-alive connections, and a closing listener fails the next request on
// them. serveHTTP reads the keys under mu, so every request after Configure
// returns is checked against the new keys. MCP requests already admitted
// with an old MCP key, or while /mcp is turned off, are canceled, as when
// the listener closes; page and API requests run to the end.
func (s *Server) Configure(c Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	mcpKey, adminKey := "", ""
	if c.MCPEnabled {
		mcpKey = c.MCPKey
	}
	if c.WebEnabled {
		adminKey = c.AdminKey
	}
	if c.Refused != "" {
		mcpKey, adminKey = "", ""
	}
	s.refused = c.Refused
	if s.state.Running && s.state.Listen == c.Listen && (mcpKey != "" || adminKey != "" && s.web != nil) {
		if mcpKey != s.key {
			for _, request := range s.requests {
				if request.mcp {
					request.cancel()
				}
			}
		}
		s.key, s.adminKey, s.state.Enabled = mcpKey, adminKey, c.MCPEnabled
		return
	}
	s.drainLocked()
	s.state = State{Enabled: c.MCPEnabled, Listen: c.Listen, Path: "/mcp"}
	s.key, s.adminKey, s.listenErr = mcpKey, adminKey, ""
	if s.neededLocked() {
		s.startLocked()
	}
}

// neededLocked reports whether the listener has anything to serve.
func (s *Server) neededLocked() bool { return s.key != "" || s.adminKey != "" && s.web != nil }

func (s *Server) startLocked() {
	listener, err := net.Listen("tcp", s.state.Listen)
	if err != nil {
		s.listenErr = "Cannot listen on public address: " + err.Error()
		generation := s.generation
		s.retries.Add(1)
		s.retry = time.AfterFunc(2*time.Second, func() {
			defer s.retries.Done()
			s.mu.Lock()
			defer s.mu.Unlock()
			if generation != s.generation {
				return
			}
			s.retry = nil
			if !s.stopped && s.neededLocked() && !s.state.Running {
				s.startLocked()
			}
		})
		return
	}
	s.listenErr = ""
	server := &http.Server{Handler: http.HandlerFunc(s.serveHTTP), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: writeTimeout, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	s.http, s.done, s.state.Running = server, make(chan struct{}), true
	done := s.done
	s.serves.Add(1)
	go func() {
		defer s.serves.Done()
		err := func() (err error) {
			// net/http recovers handler panics; protect the listener goroutine too.
			defer func() {
				if recover() != nil {
					_ = server.Close()
					err = errors.New("public listener panic")
				}
			}()
			return server.Serve(listener)
		}()
		close(done)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.http == server {
			s.state.Running = false
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.listenErr = "Public listener stopped: " + err.Error()
			}
		}
	}()
}

// stopRetryLocked stops a pending bind retry.
func (s *Server) stopRetryLocked() {
	s.generation++
	if s.retry != nil {
		if s.retry.Stop() {
			s.retries.Done()
		}
		s.retry = nil
	}
}

// drainLocked replaces the listener for Configure. MCP requests are
// canceled, as when /mcp is turned off. The listener is closed before
// drainLocked returns, so the address is free to bind again; the page and
// API requests in progress are answered by a background Shutdown, which
// closes their connections after drainTimeout or when Close is called.
func (s *Server) drainLocked() {
	s.stopRetryLocked()
	for _, request := range s.requests {
		if request.mcp {
			request.cancel()
		}
	}
	if s.http != nil {
		server := s.http
		s.drains.Add(1)
		go func() {
			defer s.drains.Done()
			ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
			defer cancel()
			go func() {
				select {
				case <-s.stopCh:
					cancel()
				case <-ctx.Done():
				}
			}()
			if server.Shutdown(ctx) != nil {
				_ = server.Close()
			}
		}()
		// Shutdown closes the listener first, and Serve then returns.
		<-s.done
		s.http = nil
	}
	s.state.Running = false
}

// closeLocked closes the listener and its connections and cancels every
// request, for Close.
func (s *Server) closeLocked() {
	s.stopRetryLocked()
	for _, request := range s.requests {
		request.cancel()
	}
	if s.http != nil {
		_ = s.http.Close()
		<-s.done
		s.http = nil
	}
	s.state.Running = false
}

// Close releases the port, cancels every request in progress, page and API
// requests included, and waits for the drains, and for their handlers up
// to handlerWait. server.Server.Shutdown cancels the engine first, which
// the management requests wait for, and waits for a configuration write
// on its own.
func (s *Server) Close() {
	s.mu.Lock()
	if !s.stopped {
		close(s.stopCh)
	}
	s.stopped = true
	s.closeLocked()
	s.mu.Unlock()
	s.drains.Wait()
	handlersDone := make(chan struct{})
	go func() {
		s.handlers.Wait()
		close(handlersDone)
	}()
	select {
	case <-handlersDone:
	case <-time.After(handlerWait):
	}
	s.retries.Wait()
	s.serves.Wait()
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func reply(w http.ResponseWriter, id json.RawMessage, result any, failure *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	out := map[string]any{"jsonrpc": "2.0", "id": id}
	if failure != nil {
		out["error"] = failure
	} else {
		out["result"] = result
	}
	_ = json.NewEncoder(w).Encode(out)
}
func supported(v string) bool { return v == "2025-03-26" || v == "2025-06-18" }
func localOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// 请求登记与停止检查共用互斥锁，防止 Close 开始等待后登记新请求。
	s.handlers.Add(1)
	ctx, cancel := context.WithCancel(r.Context())
	isMCP := r.URL.Path == "/mcp"
	s.requests[ctx] = admitted{cancel: cancel, mcp: isMCP}
	key, adminKey, web := s.key, s.adminKey, s.web
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.requests, ctx)
		s.mu.Unlock()
		s.handlers.Done()
	}()
	r = r.WithContext(ctx)
	if isMCP {
		s.serveMCP(w, r, key)
		return
	}
	if adminKey == "" || web == nil {
		writeStatus(w, http.StatusNotFound)
		return
	}
	// The page itself holds no data and asks for the key when the API
	// answers 401; a browser cannot send the key when it opens the page.
	page := r.URL.Path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
	if !page && !bearer(r, adminKey) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeStatus(w, http.StatusUnauthorized)
		return
	}
	web.ServeHTTP(w, r)
}

// bearer reports whether r carries "Authorization: Bearer <key>"; the
// scheme is case-insensitive (RFC 9110 section 11.1), the key is not. Both
// keys are hashed before the constant-time comparison, so neither the
// length nor a prefix of the key leaks.
func bearer(r *http.Request, key string) bool {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	expected := sha256.Sum256([]byte(key))
	actual := sha256.Sum256([]byte(token))
	return key != "" && strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(expected[:], actual[:]) == 1
}

// acceptsJSON reports whether the Accept lines of r, all of them and in
// any case, allow a JSON answer: application/json, application/* or */*.
// No Accept header allows any answer.
func acceptsJSON(r *http.Request) bool {
	values := r.Header.Values("Accept")
	if len(values) == 0 {
		return true
	}
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			media, _, _ := strings.Cut(item, ";")
			switch strings.ToLower(strings.TrimSpace(media)) {
			case "application/json", "application/*", "*/*":
				return true
			}
		}
	}
	return false
}

// writeStatus answers a page or API request with a JSON error.
func writeStatus(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": http.StatusText(status)})
}

// serveMCP serves /mcp. key is the MCP key, empty while /mcp is off.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request, key string) {
	start := time.Now()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if key == "" {
		w.WriteHeader(404)
		return
	}
	if origins := r.Header.Values("Origin"); len(origins) > 0 && (len(origins) != 1 || !localOrigin(origins[0])) {
		w.WriteHeader(403)
		return
	}
	if !bearer(r, key) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(401)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(405)
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !supported(v) {
		w.WriteHeader(400)
		reply(w, nil, nil, &rpcError{-32600, "Unsupported MCP protocol version"})
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		w.WriteHeader(415)
		return
	}
	if !acceptsJSON(r) {
		w.WriteHeader(406)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '[' {
		if r.Header.Get("MCP-Protocol-Version") == "2025-06-18" {
			w.WriteHeader(http.StatusBadRequest)
			reply(w, nil, nil, &rpcError{-32600, "Batch requests are not supported in this protocol version"})
			return
		}
		var batch []json.RawMessage
		if json.Unmarshal(raw, &batch) != nil {
			w.WriteHeader(http.StatusBadRequest)
			reply(w, nil, nil, &rpcError{-32700, "Parse error"})
			return
		}
		if len(batch) == 0 || len(batch) > 50 {
			w.WriteHeader(http.StatusBadRequest)
			reply(w, nil, nil, &rpcError{-32600, "Batch must contain 1-50 messages"})
			return
		}
		// Past the deadline the remaining tool calls are answered with
		// errBatchTimeout without being run; see callTool.
		ctx, cancel := context.WithDeadlineCause(r.Context(), start.Add(s.batchTimeout), errBatchTimeout)
		defer cancel()
		r = r.WithContext(ctx)
		results := []json.RawMessage{}
		for _, message := range batch {
			buffer := &messageWriter{header: make(http.Header)}
			s.handleMessage(buffer, r, message)
			if buffer.Len() > 0 {
				results = append(results, json.RawMessage(bytes.TrimSpace(buffer.Bytes())))
			}
		}
		if len(results) == 0 {
			w.WriteHeader(202)
			return
		}
		_ = json.NewEncoder(w).Encode(results)
		return
	}
	s.handleMessage(w, r, raw)
}

type messageWriter struct {
	bytes.Buffer
	header http.Header
}

func (w *messageWriter) Header() http.Header { return w.header }
func (w *messageWriter) WriteHeader(int)     {}

func (s *Server) handleMessage(w http.ResponseWriter, r *http.Request, raw []byte) {
	var req request
	if !json.Valid(raw) {
		w.WriteHeader(http.StatusBadRequest)
		reply(w, nil, nil, &rpcError{-32700, "Parse error"})
		return
	}
	if err := json.Unmarshal(raw, &req); err != nil || req.JSONRPC != "2.0" || (len(req.ID) > 0 && req.ID[0] != '"' && (req.ID[0] < '0' || req.ID[0] > '9') && req.ID[0] != '-' && string(req.ID) != "null") {
		w.WriteHeader(http.StatusBadRequest)
		reply(w, nil, nil, &rpcError{-32600, "Invalid Request"})
		return
	}
	if req.Method == "" {
		valid := len(req.ID) > 0 && (len(req.Result) > 0) != (len(req.Error) > 0)
		if len(req.Error) > 0 {
			var failure struct {
				Code    *int    `json:"code"`
				Message *string `json:"message"`
			}
			valid = valid && json.Unmarshal(req.Error, &failure) == nil && failure.Code != nil && failure.Message != nil
		}
		if valid {
			w.WriteHeader(http.StatusAccepted)
		} else {
			reply(w, nil, nil, &rpcError{-32600, "Invalid Request"})
		}
		return
	}
	if len(req.Result) > 0 || len(req.Error) > 0 {
		reply(w, nil, nil, &rpcError{-32600, "Invalid Request"})
		return
	}
	if len(req.ID) == 0 {
		// Notifications never receive a JSON-RPC response.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &params) != nil || params.ProtocolVersion == "" {
			reply(w, req.ID, nil, &rpcError{-32602, "protocolVersion is required"})
			return
		}
		version := params.ProtocolVersion
		if !supported(version) {
			version = "2025-06-18"
		}
		reply(w, req.ID, map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "lamplighter", "version": s.version}, "instructions": "Quota forecasts are estimates, not guarantees. Check freshness and reset times before scheduling a retry. Model routing candidates are not a routing guarantee."}, nil)
	case "ping":
		reply(w, req.ID, map[string]any{}, nil)
	case "tools/list":
		reply(w, req.ID, map[string]any{"tools": toolDefinitions()}, nil)
	case "tools/call":
		var params struct {
			Name      string                     `json:"name"`
			Arguments map[string]json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &params) != nil || !knownTool(params.Name) {
			reply(w, req.ID, nil, &rpcError{-32602, "Invalid tool or arguments"})
			return
		}
		arguments := map[string]string{}
		for name, value := range params.Arguments {
			var text string
			if name == "limit" {
				var n int
				if json.Unmarshal(value, &n) != nil || string(value) == "null" {
					reply(w, req.ID, nil, &rpcError{-32602, "limit must be an integer"})
					return
				}
				text = fmt.Sprint(n)
			} else if json.Unmarshal(value, &text) != nil || string(value) == "null" {
				reply(w, req.ID, nil, &rpcError{-32602, "Arguments must be strings except limit"})
				return
			}
			arguments[name] = text
		}
		if err := validateArguments(params.Name, arguments); err != nil {
			reply(w, req.ID, nil, &rpcError{-32602, redact.Text(err.Error())})
			return
		}
		value, err := s.callTool(r.Context(), params.Name, arguments)
		if errors.Is(err, errServerBusy) {
			reply(w, req.ID, nil, &rpcError{-32000, "MCP server is busy"})
			return
		}
		if err != nil {
			// The error leaves the process: redacted, as every error text
			// of the MCP answers is.
			reply(w, req.ID, map[string]any{"content": []any{map[string]string{"type": "text", "text": redact.Text(err.Error())}}, "isError": true}, nil)
			return
		}
		data, err := json.Marshal(value)
		if err != nil {
			reply(w, req.ID, nil, &rpcError{-32603, "Internal error"})
			return
		}
		reply(w, req.ID, map[string]any{"content": []any{map[string]string{"type": "text", "text": string(data)}}}, nil)
	default:
		reply(w, req.ID, nil, &rpcError{-32601, "Method not found"})
	}
}

var errServerBusy = errors.New("MCP server is busy")

// errBatchTimeout answers the calls of a batch left when its time is up.
var errBatchTimeout = errors.New("The batch ran out of time and this call was not run; send it again in a smaller batch")

func (s *Server) callTool(ctx context.Context, name string, arguments map[string]string) (any, error) {
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	// 每次工具调用独立占用名额，批处理与其他请求共享服务级并发上限。
	select {
	case s.toolSlots <- struct{}{}:
		defer func() { <-s.toolSlots }()
	default:
		return nil, errServerBusy
	}
	timeout := s.queryTimeout
	if name == "refresh_quotas" {
		timeout = s.refreshTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.backend.CallTool(ctx, name, arguments)
}

func knownTool(name string) bool {
	return name == "list_quotas" || name == "get_quota_history" || name == "refresh_quotas" || name == "get_quota_events" || name == "get_notifications"
}
func argumentNames(name string) []string {
	switch name {
	case "list_quotas":
		return []string{"provider", "account", "model"}
	case "get_quota_history":
		return []string{"provider", "account", "window", "range"}
	case "refresh_quotas":
		return []string{"account"}
	case "get_notifications":
		return []string{"after", "since", "limit"}
	default:
		return []string{"since", "limit"}
	}
}
func validateArguments(name string, args map[string]string) error {
	for key := range args {
		found := false
		for _, allowed := range argumentNames(name) {
			if key == allowed {
				found = true
			}
		}
		if !found {
			return errors.New("Unknown argument: " + key)
		}
	}
	return nil
}
func toolDefinitions() []any {
	descriptions := map[string]string{
		"list_quotas":       "Read current quota windows grouped by provider and quota pool, weighted remaining totals and earliest account exhaustion. Per-account fields include remaining percent, reset/start state, forecast consumption in percentage points per hour, estimated exhaustion and pre-reset risk, seven-day even-pace budget, freshness/source/error/credential state (credential_invalid, account_suspended), next ignition, plan and weight. A window Magpie read has read_at, when Magpie read it, which age_seconds and stale follow. Antigravity (agy-cli) figures are Magpie's last reading of the account. Magpie reads an Antigravity account when refreshed in Magpie, on the Lamplighter page, or with refresh_quotas for that single account, and may read agy's signed-in account on its own; refreshing all accounts skips it. An Antigravity account Magpie has not read yet is listed under accounts_without_windows with usage_not_read=true, a usage_note and next_ignition, and no quota figures; its remaining quota is unknown, neither 0% nor 100%. Claude figures are Magpie's last reading of the account, which Magpie takes from Claude Code's replies or with Claude Code's /usage; usage outside Magpie shows after Magpie reads the account again. This plugin asks Magpie to refresh a reading 6 hours old, less often while refreshes bring no new reading; Magpie may run /usage for it, defer the read, or be unable to read the account (such as one added by a setup-token). When Magpie's last read of a Claude account failed, the account carries the error, its windows are not counted as reset, and it is not ignited automatically; when Magpie has no reading of it to stand by, it stays in its quota pool with quota_unreadable=true, unreadable_reason (Magpie's reason) and no windows, and counts in no total. When Magpie says the account must be signed in again, credential_invalid=true. Time objects contain ISO 8601 with timezone and relative time. Null means unknown. Forecasts are estimates. When the quota history cannot be read, history_unavailable=true: current quota figures are returned as usual, and the forecasts that need the history (rates and exhaustion estimates other than seven-day ones) are null. Model filtering returns conservative candidate pools with certain=false because Magpie's aliases, routing rules and live account selection are not visible to this plugin. Accounts use the first note line with embedded emails masked, else *** plus the email user name's last two characters (or all characters if shorter; e.g. ***rk), else account-number. Duplicate labels receive unique #n suffixes; full emails are never returned.",
		"get_quota_history": "Read downsampled quota history, including retired windows. An account Magpie cannot read keeps its quota pool name. At most 2000 points total and 200 per series. provider is a provider ID; account is an exact account label or email. window accepts 5h, 7d or a window ID. range accepts 1h, 3h, 6h, 12h, 24h, 26h, 4d, 8d, 15d, 1mo, 36d (default 24h). Each point has timestamp, relative time, remaining percent and active/passive source.",
		"refresh_quotas":    "Request an active quota refresh for all accounts or one exact account label or email. Requires a running engine, but does not wait for its first full poll. A non-running engine returns ready=false, state=starting and retry_after_seconds=30. This response does not consume the refresh limit. Running-engine attempts are globally limited to once per 60 seconds, including refresh failures. Ambiguous account filters are rejected. Throttled calls return ok=false with error and cooldown (global or account), plus retry_after_seconds and retry_at when known. The refresh runs at most 48 seconds once the engine takes it. Lamplighter itself waits at most 50 seconds on the tool route used by Magpie and 180 seconds on its own /mcp endpoint (Lamplighter's own wait limits, not the host's); when the engine is busy and does not take the refresh in time, the call ends with a timeout error, and queued work may still complete. Antigravity (agy-cli) accounts are skipped when refreshing all accounts (listed under skipped with the reason), because each Magpie read sends a request to Google through the official agy client; specify one exact Antigravity account to refresh it through Magpie. Each Claude or Antigravity (agy-cli) account is refreshed at most once in 10 minutes, shared with page refreshes and surviving plugin restarts; Magpie may read it through Claude Code or the official agy client, defer the read, or be unable to read the account. A refresh during cooldown fails without asking Magpie, and a failed or stale refresh returns ok=false while Magpie's last reading stays. Read list_quotas afterward for per-account freshness and errors.",
		"get_quota_events":  "Read recent quota reset, exhaustion, ignition success/failure and credential problem events, newest first. credential_invalid events carry reason auth, suspended or rate_limited and source ignite or query; credential events of an account without quota groups yet have an empty group. since is an RFC3339 timestamp with timezone; limit is an integer, 1-100 (default 50). In-memory retention is at most 200 events of all kinds. Account filters elsewhere use exact account labels or email, never credential paths.",
		"get_notifications": "Read the notifications Lamplighter keeps for MCP clients, oldest first: quota levels (notice, low, critical, exhausted), recovery, reminder, and reset signals of public sites (reset_scheduled, reset_completed). The user chooses the types and scopes on the Lamplighter page; the MCP channel is off by default and needs no push channel. Reading consumes nothing: each client keeps its own cursor. To subscribe, call once with after=latest, which returns only the current cursor, then poll with after set to the last returned cursor; repeat at once while has_more=true, and leave out items whose id was seen before. Without after and since, returns the newest page. after returns the items behind a cursor; since returns the items from an RFC3339 time on, inclusive, and the next page is read with after. after and since exclude each other. cursor is opaque. gap=true means that items asked for are no longer kept, or that the cursor belongs to an inbox that was rebuilt; the page then starts at the oldest item kept. At most 1000 notifications are kept, for 30 days, across restarts. enabled=false means that the user turned the channel off, which also deletes its notifications. Each item is about one window and has id, time (when it was recorded, UTC), type, scope (account, total: weighted window quota or pool availability, or global: a site's signal), provider, and as far as known group, account (an account label as in list_quotas at that time), window, remaining_percent, reset_at, source (agy_reset, codex_reset), models and confidence (0-100). For scope total and window availability, available_accounts counts confirmed usable accounts among total_accounts. remaining_percent is their unweighted share; recovery steps forecast that share. After a cross-window outage, availability and weighted window recoveries may arrive together with distinct IDs. A single window recovering need not make an account usable. reset_at is a stated or predicted time and does not show that quota is available; read list_quotas for that. An exhausted item also has recovery_estimate, a forecast made with the notification and no sign that quota is back: steps, earliest first, each with at (RFC3339, in Lamplighter's time zone) and remaining_percent, the cumulative percentage of this window expected to be usable from then on without new use, counting every used-up window that applies to the account; incomplete=true when the time of some account is unknown or later steps are left out, with steps empty when no time is known; and, when known, other_windows, the window and remaining_percent of the other windows of the same scope and quota group at that time. Returns ready=false and state=starting with retry_after_seconds=30 and no cursor while the engine starts; keep the last cursor and retry.",
	}
	var out []any
	for _, name := range []string{"list_quotas", "get_quota_history", "refresh_quotas", "get_quota_events", "get_notifications"} {
		props := map[string]any{}
		for _, arg := range argumentNames(name) {
			props[arg] = map[string]string{"type": "string", "description": map[string]string{"provider": "Provider ID, e.g. codex or claude; omitted means all.", "account": "Exact returned account label (unique), base label before #n, original first note line, or full email; omitted means all. Shared base labels or note names select multiple accounts, which refresh rejects. Exact returned labels take priority over other matches.", "model": "Magpie model ID or alias. Returns conservative candidates, never a definitive routing claim.", "window": "Window kind (5h, 7d) or exact window ID.", "range": "Named history range; default 24h.", "since": "RFC3339 timestamp with timezone; omitted means all retained events.", "limit": "Integer, 1-100; default 50."}[arg]}
		}
		if name == "get_quota_events" {
			props["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Maximum events, default 50."}
		}
		if name == "get_notifications" {
			props["after"] = map[string]string{"type": "string", "description": "Cursor returned by an earlier call; returns the items behind it. latest returns no items, only the current cursor."}
			props["since"] = map[string]string{"type": "string", "description": "RFC3339 timestamp with timezone, inclusive; not together with after."}
			props["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Maximum notifications, default 50."}
		}
		description := descriptions[name]
		if name != "refresh_quotas" && name != "get_notifications" {
			description += " Returns ready=false, certain=false and state=starting with retry_after_seconds=30 instead of data until the engine runs and completes its first full poll; a credential-list failure counts as ready. These are successful tool results, not errors."
		}
		out = append(out, map[string]any{"name": name, "description": description, "inputSchema": map[string]any{"type": "object", "properties": props, "additionalProperties": false}})
	}
	return out
}
