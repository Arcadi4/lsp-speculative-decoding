package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxRPCMessage = 16 << 20
	maxRPCHeaders = 64
)

var errClientClosed = errors.New("lsp client closed")

// rpcClient speaks JSON-RPC over a child process's stdin/stdout. It survives
// across requests; the gopls process is persistent.
type rpcClient struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Writer

	writeMu sync.Mutex
	pending sync.Map // int64 -> chan rpcResult
	nextID  atomic.Int64

	done     chan struct{}
	failOnce sync.Once
	failMu   sync.Mutex
	failErr  error

	onRequest func(method string, params json.RawMessage) any
}

type rpcResult struct {
	body json.RawMessage
	err  error
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcIncoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("lsp error %d: %s", e.Code, e.Message)
}

func newRPCClient(path, dir string, stderr io.Writer, onRequest func(string, json.RawMessage) any) (*rpcClient, error) {
	cmd := exec.Command(path)
	cmd.Dir = dir
	cmd.Stderr = stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	c := &rpcClient{
		cmd:       cmd,
		stdin:     stdin,
		out:       bufio.NewWriterSize(stdin, 64<<10),
		done:      make(chan struct{}),
		onRequest: onRequest,
	}
	go c.readLoop(stdout)
	return c, nil
}

func (c *rpcClient) pid() int {
	if c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

func (c *rpcClient) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		body, err := readFrame(br)
		if err != nil {
			c.fail(fmt.Errorf("lsp read: %w", err))
			return
		}
		var msg rpcIncoming
		if err := json.Unmarshal(body, &msg); err != nil {
			c.fail(fmt.Errorf("lsp decode: %w", err))
			return
		}
		c.dispatch(&msg)
	}
}

func (c *rpcClient) dispatch(msg *rpcIncoming) {
	hasID := len(msg.ID) > 0 && !isNullJSON(msg.ID)
	switch {
	case hasID && msg.Method != "":
		var result any
		if c.onRequest != nil {
			result = c.onRequest(msg.Method, msg.Params)
		}
		c.respond(msg.ID, result)
	case hasID:
		id, ok := decodeID(msg.ID)
		if !ok {
			return
		}
		if chAny, ok := c.pending.LoadAndDelete(id); ok {
			ch := chAny.(chan rpcResult)
			if msg.Error != nil {
				ch <- rpcResult{err: msg.Error}
			} else {
				ch <- rpcResult{body: msg.Result}
			}
		}
	default:
		// Server notification (logs, diagnostics, progress): ignored.
	}
}

func (c *rpcClient) respond(id json.RawMessage, result any) {
	body, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", id, result})
	if err != nil {
		return
	}
	_ = c.write(body)
}

func decodeID(raw json.RawMessage) (int64, bool) {
	var id int64
	if err := json.Unmarshal(raw, &id); err != nil {
		return 0, false
	}
	return id, true
}

func (c *rpcClient) write(body []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	select {
	case <-c.done:
		return c.closedErr()
	default:
	}
	if _, err := fmt.Fprintf(c.out, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		c.fail(err)
		return err
	}
	if _, err := c.out.Write(body); err != nil {
		c.fail(err)
		return err
	}
	if err := c.out.Flush(); err != nil {
		c.fail(err)
		return err
	}
	return nil
}

func (c *rpcClient) request(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan rpcResult, 1)
	c.pending.Store(id, ch)
	defer c.pending.Delete(id)

	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	if err := c.write(body); err != nil {
		return err
	}

	select {
	case res := <-ch:
		return decodeRPCResult(res, out)
	case <-ctx.Done():
		// A late response is dropped by dispatch (pending entry deleted).
		return ctx.Err()
	case <-c.done:
		select {
		case res := <-ch:
			return decodeRPCResult(res, out)
		default:
			return c.closedErr()
		}
	}
}

func decodeRPCResult(res rpcResult, out any) error {
	if res.err != nil {
		return res.err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(res.body, out)
}

func (c *rpcClient) notify(method string, params any) error {
	body, err := json.Marshal(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	return c.write(body)
}

func (c *rpcClient) fail(err error) {
	c.failOnce.Do(func() {
		c.failMu.Lock()
		c.failErr = err
		c.failMu.Unlock()
		close(c.done)
		c.pending.Range(func(k, v any) bool {
			c.pending.Delete(k)
			select {
			case v.(chan rpcResult) <- rpcResult{err: err}:
			default:
			}
			return true
		})
	})
}

func (c *rpcClient) closedErr() error {
	c.failMu.Lock()
	defer c.failMu.Unlock()
	if c.failErr != nil {
		return c.failErr
	}
	return errClientClosed
}

func (c *rpcClient) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = c.request(ctx, "shutdown", nil, nil)
	cancel()
	_ = c.notify("exit", nil)
	_ = c.stdin.Close()

	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_ = c.cmd.Wait()
	c.fail(errClientClosed)
}

func readFrame(br *bufio.Reader) ([]byte, error) {
	length := -1
	for i := 0; ; i++ {
		if i > maxRPCHeaders {
			return nil, errors.New("too many LSP headers")
		}
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("malformed LSP header %q", line)
		}
		if strings.EqualFold(strings.TrimSpace(key), "content-length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid Content-Length %q", value)
			}
			length = n
		}
	}
	if length < 0 {
		return nil, errors.New("missing Content-Length header")
	}
	if length > maxRPCMessage {
		return nil, fmt.Errorf("LSP message of %d bytes exceeds limit", length)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(br, body); err != nil {
		return nil, err
	}
	return body, nil
}

// lspSource owns the persistent gopls process and mirrors the committed source
// into it with textDocument/didOpen + full-text didChange notifications.
type lspSource struct {
	cfg     lspConfig
	rootDir string
	rootURI string
	uri     string

	mu        sync.Mutex
	client    *rpcClient
	opened    bool
	version   int
	lastDoc   string
	nextStart time.Time
	timeouts  int
}

type lspConfig struct {
	goplsPath   string
	root        string
	file        string
	timeout     time.Duration
	initTimeout time.Duration
	log         *log.Logger
	stderr      io.Writer
}

func newLSPSource(cfg lspConfig) (*lspSource, error) {
	if cfg.timeout <= 0 {
		cfg.timeout = 3 * time.Second
	}
	if cfg.initTimeout <= 0 {
		cfg.initTimeout = 15 * time.Second
	}
	if cfg.log == nil {
		cfg.log = log.New(io.Discard, "", 0)
	}
	if cfg.stderr == nil {
		cfg.stderr = os.Stderr
	}

	root, err := filepath.Abs(cfg.root)
	if err != nil {
		return nil, fmt.Errorf("resolve -root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("-root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("-root %q is not a directory", root)
	}
	if !filepath.IsLocal(cfg.file) {
		return nil, fmt.Errorf("-file %q must be a local path inside -root", cfg.file)
	}
	rootURI := (&url.URL{Scheme: "file", Path: root}).String()
	return &lspSource{
		cfg:     cfg,
		rootDir: root,
		rootURI: rootURI,
		uri:     (&url.URL{Scheme: "file", Path: filepath.Join(root, cfg.file)}).String(),
	}, nil
}

// Warm starts gopls and completes the initialize handshake.
func (s *lspSource) Warm(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureLocked(ctx)
}

func (s *lspSource) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
}

func (s *lspSource) Complete(ctx context.Context, doc string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := s.completionLocked(ctx, doc, endPosition(doc))
	if err != nil {
		return "", false, err
	}
	suffix, ok := normalizeCompletion(doc, raw)
	return suffix, ok, nil
}

// CompletionItems returns every completion item gopls offers at pos, including
// items that cannot be expressed as a pure append. It is used by the index
// producer, which only needs identifier labels.
func (s *lspSource) CompletionItems(ctx context.Context, doc string, pos position) ([]completionItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := s.completionLocked(ctx, doc, pos)
	if err != nil {
		return nil, err
	}
	return decodeCompletionItems(raw)
}

func (s *lspSource) completionLocked(ctx context.Context, doc string, pos position) (json.RawMessage, error) {
	if err := s.ensureLocked(ctx); err != nil {
		return nil, err
	}
	if err := s.syncLocked(doc); err != nil {
		s.resetLocked()
		return nil, err
	}

	params := completionParams{
		TextDocument: textDocumentIdentifier{URI: s.uri},
		Position:     pos,
		Context:      &completionContext{TriggerKind: 1}, // Invoked
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
	defer cancel()

	var raw json.RawMessage
	err := s.client.request(reqCtx, "textDocument/completion", params, &raw)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			// Keep the process: the next full-text didChange resynchronizes
			// the overlay, and a late response is ignored by ID.
			s.timeouts++
			if s.timeouts >= 3 {
				s.cfg.log.Printf("gopls timed out %d times; restarting", s.timeouts)
				s.resetLocked()
				s.timeouts = 0
			}
		case errors.Is(err, context.Canceled):
			// Caller went away; the overlay may be one change ahead of the
			// last completion, which the next didChange repairs.
		default:
			s.resetLocked()
		}
		return nil, err
	}
	s.timeouts = 0
	return raw, nil
}

// DocumentSymbols returns the top-level symbols gopls reports for doc.
func (s *lspSource) DocumentSymbols(ctx context.Context, doc string) ([]documentSymbol, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureLocked(ctx); err != nil {
		return nil, err
	}
	if err := s.syncLocked(doc); err != nil {
		s.resetLocked()
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.timeout)
	defer cancel()

	var symbols []documentSymbol
	params := struct {
		TextDocument textDocumentIdentifier `json:"textDocument"`
	}{TextDocument: textDocumentIdentifier{URI: s.uri}}
	if err := s.client.request(reqCtx, "textDocument/documentSymbol", params, &symbols); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			s.resetLocked()
		}
		return nil, err
	}
	return symbols, nil
}

func (s *lspSource) ensureLocked(ctx context.Context) error {
	if s.client != nil {
		return nil
	}
	if !s.nextStart.IsZero() && time.Now().Before(s.nextStart) {
		return errors.New("gopls restart cooling down after a failure")
	}
	s.nextStart = time.Now().Add(2 * time.Second)

	client, err := newRPCClient(s.cfg.goplsPath, s.rootDir, s.cfg.stderr, s.handleServerRequest)
	if err != nil {
		return fmt.Errorf("start gopls: %w", err)
	}

	initCtx, cancel := context.WithTimeout(ctx, s.cfg.initTimeout)
	defer cancel()
	params := initializeParams{
		ProcessID: os.Getpid(),
		ClientInfo: clientInfo{
			Name:    "llama.cpp-lsp-draft",
			Version: "1",
		},
		RootURI:          s.rootURI,
		WorkspaceFolders: []workspaceFolder{{URI: s.rootURI, Name: filepath.Base(s.rootDir)}},
		Capabilities: clientCapabilities{
			TextDocument: textDocumentClientCapabilities{
				Synchronization: synchronizationClientCapabilities{},
				Completion: completionClientCapabilities{
					ContextSupport: true,
					CompletionItem: completionItemClientCapabilities{
						SnippetSupport:       false,
						InsertReplaceSupport: false,
					},
				},
			},
			Workspace: workspaceClientCapabilities{
				WorkspaceFolders: true,
				Configuration:    false,
				ApplyEdit:        false,
			},
		},
	}
	var result initializeResult
	if err := client.request(initCtx, "initialize", params, &result); err != nil {
		client.stop()
		return fmt.Errorf("initialize gopls: %w", err)
	}
	if err := client.notify("initialized", struct{}{}); err != nil {
		client.stop()
		return fmt.Errorf("gopls initialized notification: %w", err)
	}
	if len(result.Capabilities.CompletionProvider) == 0 || isNullJSON(result.Capabilities.CompletionProvider) {
		s.cfg.log.Printf("warning: gopls reports no completion provider")
	}

	s.client = client
	s.opened = false
	s.version = 0
	s.lastDoc = ""
	s.nextStart = time.Time{}
	s.timeouts = 0
	s.cfg.log.Printf("gopls started (pid=%d root=%s)", client.pid(), s.rootDir)
	return nil
}

func (s *lspSource) syncLocked(doc string) error {
	if !s.opened {
		params := didOpenParams{TextDocument: textDocumentItem{
			URI:        s.uri,
			LanguageID: "go",
			Version:    1,
			Text:       doc,
		}}
		if err := s.client.notify("textDocument/didOpen", params); err != nil {
			return fmt.Errorf("didOpen: %w", err)
		}
		s.opened = true
		s.version = 1
		s.lastDoc = doc
		return nil
	}
	if doc == s.lastDoc {
		return nil
	}
	s.version++
	params := didChangeParams{
		TextDocument: versionedTextDocumentIdentifier{URI: s.uri, Version: s.version},
		ContentChanges: []textDocumentContentChangeEvent{
			{Text: doc}, // full replacement; Range omitted
		},
	}
	if err := s.client.notify("textDocument/didChange", params); err != nil {
		return fmt.Errorf("didChange: %w", err)
	}
	s.lastDoc = doc
	return nil
}

func (s *lspSource) resetLocked() {
	if s.client != nil {
		s.client.stop()
		s.client = nil
	}
	s.opened = false
	s.version = 0
	s.lastDoc = ""
}

func (s *lspSource) handleServerRequest(method string, params json.RawMessage) any {
	switch method {
	case "workspace/configuration":
		var p struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(params, &p); err == nil {
			return make([]any, len(p.Items))
		}
		return []any{}
	case "workspace/applyEdit":
		return map[string]any{"applied": false}
	case "workspace/workspaceFolders":
		return []workspaceFolder{{URI: s.rootURI, Name: filepath.Base(s.rootDir)}}
	}
	return nil
}

// Minimal LSP payloads.

type clientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type workspaceFolder struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

type textDocumentIdentifier struct {
	URI string `json:"uri"`
}

type versionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

type textDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
}

type textDocumentContentChangeEvent struct {
	Text string `json:"text"`
}

type didOpenParams struct {
	TextDocument textDocumentItem `json:"textDocument"`
}

type didChangeParams struct {
	TextDocument   versionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []textDocumentContentChangeEvent `json:"contentChanges"`
}

type completionParams struct {
	TextDocument textDocumentIdentifier `json:"textDocument"`
	Position     position               `json:"position"`
	Context      *completionContext     `json:"context,omitempty"`
}

type completionContext struct {
	TriggerKind int `json:"triggerKind"`
}

type initializeParams struct {
	ProcessID        int                `json:"processId"`
	ClientInfo       clientInfo         `json:"clientInfo"`
	RootURI          string             `json:"rootUri"`
	WorkspaceFolders []workspaceFolder  `json:"workspaceFolders"`
	Capabilities     clientCapabilities `json:"capabilities"`
}

type initializeResult struct {
	Capabilities struct {
		CompletionProvider json.RawMessage `json:"completionProvider"`
	} `json:"capabilities"`
}

type clientCapabilities struct {
	TextDocument textDocumentClientCapabilities `json:"textDocument"`
	Workspace    workspaceClientCapabilities    `json:"workspace"`
}

type textDocumentClientCapabilities struct {
	Synchronization synchronizationClientCapabilities `json:"synchronization"`
	Completion      completionClientCapabilities      `json:"completion"`
}

type synchronizationClientCapabilities struct {
	DynamicRegistration bool `json:"dynamicRegistration"`
	DidSave             bool `json:"didSave"`
	WillSave            bool `json:"willSave"`
}

type completionClientCapabilities struct {
	DynamicRegistration bool                             `json:"dynamicRegistration"`
	ContextSupport      bool                             `json:"contextSupport"`
	CompletionItem      completionItemClientCapabilities `json:"completionItem"`
}

type completionItemClientCapabilities struct {
	SnippetSupport       bool `json:"snippetSupport"`
	InsertReplaceSupport bool `json:"insertReplaceSupport"`
}

type workspaceClientCapabilities struct {
	ApplyEdit        bool `json:"applyEdit"`
	WorkspaceFolders bool `json:"workspaceFolders"`
	Configuration    bool `json:"configuration"`
}
