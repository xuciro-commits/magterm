package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/url"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/mcp/jsonrpc"
)

type MethodHandler func(ctx context.Context, method string, req Request) (Result, error)
type Middleware func(MethodHandler) MethodHandler
type ToolHandler func(ctx context.Context, req *CallToolRequest) (*CallToolResult, error)
type ToolHandlerFor[In, Out any] func(ctx context.Context, req *CallToolRequest, input In) (*CallToolResult, Out, error)
type ResourceHandler func(ctx context.Context, req *ReadResourceRequest) (*ReadResourceResult, error)

type ServerOptions struct {
	Instructions       string
	Capabilities       *ServerCapabilities
	InitializedHandler func(context.Context, *InitializedRequest)
}

type serverTool struct {
	tool    *Tool
	handler ToolHandler
}

type serverResource struct {
	resource *Resource
	handler  ResourceHandler
}

type serverResourceTemplate struct {
	template *ResourceTemplate
	handler  ResourceHandler
}

type customHandler struct {
	decode func(json.RawMessage) (any, error)
	invoke func(context.Context, *ServerSession, any) (Result, error)
}

type Server struct {
	impl              *Implementation
	opts              ServerOptions
	mu                sync.RWMutex
	tools             []serverTool
	resources         []serverResource
	resourceTemplates []serverResourceTemplate
	customMethods     map[string]customHandler
	middlewares       []Middleware
	sessions          map[*ServerSession]struct{}
}

func NewServer(impl *Implementation, opts *ServerOptions) *Server {
	if impl == nil {
		impl = &Implementation{Name: "mcp-server", Version: "1.0.0"}
	}
	var o ServerOptions
	if opts != nil {
		o = *opts
	}
	return &Server{
		impl:          impl,
		opts:          o,
		customMethods: map[string]customHandler{},
		sessions:      map[*ServerSession]struct{}{},
	}
}

func AddTool[In, Out any](s *Server, t *Tool, h ToolHandlerFor[In, Out]) {
	if t == nil || t.Name == "" {
		panic("AddTool: tool name is required")
	}
	tt := *t
	if tt.InputSchema == nil {
		tt.InputSchema = schemaForType(reflect.TypeFor[In]())
	}
	th := func(ctx context.Context, req *CallToolRequest) (*CallToolResult, error) {
		var in In
		if req.Params != nil && len(req.Params.Arguments) > 0 && string(req.Params.Arguments) != "null" {
			if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
				return &CallToolResult{
					IsError: true,
					Content: []Content{&TextContent{Text: err.Error()}},
				}, nil
			}
		}
		res, out, err := h(ctx, req, in)
		if err != nil {
			var wireErr *jsonrpc.Error
			if errors.As(err, &wireErr) {
				return nil, wireErr
			}
			return &CallToolResult{
				IsError: true,
				Content: []Content{&TextContent{Text: err.Error()}},
			}, nil
		}
		if res == nil {
			res = &CallToolResult{}
		}
		if !nilResult(out) && nilResult(res.StructuredContent) {
			res.StructuredContent = out
			if len(res.Content) == 0 {
				if b, err := json.Marshal(out); err == nil {
					res.Content = []Content{&TextContent{Text: string(b)}}
				}
			}
		}
		return res, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.tools {
		if s.tools[i].tool.Name == tt.Name {
			changed := !reflect.DeepEqual(s.tools[i].tool, &tt)
			s.tools[i] = serverTool{tool: &tt, handler: th}
			if changed {
				s.toolsChangedLocked()
			}
			return
		}
	}
	s.tools = append(s.tools, serverTool{tool: &tt, handler: th})
	s.toolsChangedLocked()
}

func (s *Server) Tools() []*Tool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tools := make([]*Tool, 0, len(s.tools))
	for _, st := range s.tools {
		raw, err := json.Marshal(st.tool)
		if err != nil {
			panic(err)
		}
		var tool Tool
		if err := json.Unmarshal(raw, &tool); err != nil {
			panic(err)
		}
		tools = append(tools, &tool)
	}
	return tools
}

func ToolCatalogHash(tools []*Tool) string {
	ordered := slices.Clone(tools)
	slices.SortFunc(ordered, func(a, b *Tool) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	raw, err := json.Marshal(ordered)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

func (s *Server) toolsChangedLocked() {
	if s.opts.Capabilities == nil || s.opts.Capabilities.Tools == nil || !s.opts.Capabilities.Tools.ListChanged {
		return
	}
	for ss := range s.sessions {
		if ss.initialized.Load() {
			select {
			case ss.toolsChanged <- struct{}{}:
			default:
			}
		}
	}
}

func (s *Server) AddResource(r *Resource, h ResourceHandler) {
	if r == nil || r.URI == "" {
		panic("AddResource: resource URI required")
	}
	if _, err := url.Parse(r.URI); err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *r
	for i := range s.resources {
		if s.resources[i].resource.URI == cp.URI {
			s.resources[i] = serverResource{resource: &cp, handler: h}
			return
		}
	}
	s.resources = append(s.resources, serverResource{resource: &cp, handler: h})
}

func (s *Server) AddResourceTemplate(t *ResourceTemplate, h ResourceHandler) {
	if t == nil || t.URITemplate == "" {
		panic("AddResourceTemplate: URITemplate required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *t
	for i := range s.resourceTemplates {
		if s.resourceTemplates[i].template.URITemplate == cp.URITemplate {
			s.resourceTemplates[i] = serverResourceTemplate{template: &cp, handler: h}
			return
		}
	}
	s.resourceTemplates = append(s.resourceTemplates, serverResourceTemplate{template: &cp, handler: h})
}

func (s *Server) AddReceivingMiddleware(mw ...Middleware) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.middlewares = append(s.middlewares, mw...)
}

func AddReceivingCustomMethod[P, R any](s *Server, method string, fn func(context.Context, *ServerSession, P) (R, error)) error {
	if method == "" {
		return errors.New("custom method name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.customMethods[method] = customHandler{
		decode: func(raw json.RawMessage) (any, error) {
			var p P
			if len(raw) == 0 || string(raw) == "null" {
				pt := reflect.TypeFor[P]()
				if pt != nil && pt.Kind() == reflect.Pointer {
					p = reflect.New(pt.Elem()).Interface().(P)
				}
				return p, nil
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
			}
			return p, nil
		},
		invoke: func(ctx context.Context, ss *ServerSession, p any) (Result, error) {
			return fn(ctx, ss, p.(P))
		},
	}
	return nil
}

func (s *Server) capabilities() *ServerCapabilities {
	s.mu.RLock()
	defer s.mu.RUnlock()
	caps := s.opts.Capabilities.clone()
	if len(s.tools) > 0 && caps.Tools == nil {
		caps.Tools = &ToolCapabilities{}
	}
	if (len(s.resources) > 0 || len(s.resourceTemplates) > 0) && caps.Resources == nil {
		caps.Resources = &ResourceCapabilities{}
	}
	if s.opts.Capabilities == nil && caps.Logging == nil {
		caps.Logging = &LoggingCapabilities{}
	}
	return caps
}

func (s *Server) sessionCapabilities(ss *ServerSession) *ServerCapabilities {
	caps := s.capabilities()
	if (ss == nil || ss.conn == nil) && caps.Tools != nil {
		tools := *caps.Tools
		tools.ListChanged = false
		caps.Tools = &tools
	}
	return caps
}

func (s *Server) baseHandler(ctx context.Context, method string, req Request) (Result, error) {
	ss := req.GetSession()
	switch method {
	case "ping":
		return map[string]any{}, nil
	case "server/discover":
		return &DiscoverResult{
			ResultType:        "complete",
			SupportedVersions: slices.Clone(supportedProtocolVersions),
			Capabilities:      s.sessionCapabilities(ss),
			ServerInfo:        s.impl,
			Instructions:      s.opts.Instructions,
		}, nil
	case "initialize":
		p, _ := req.GetParams().(*InitializeParams)
		ver := "2025-11-25"
		if p != nil && p.ProtocolVersion != "" {
			if slices.Contains(supportedProtocolVersions, p.ProtocolVersion) {
				ver = p.ProtocolVersion
			}
		}
		return &InitializeResult{
			ProtocolVersion: ver,
			Capabilities:    s.sessionCapabilities(ss),
			ServerInfo:      s.impl,
			Instructions:    s.opts.Instructions,
		}, nil
	case "tools/list":
		s.mu.RLock()
		tools := make([]*Tool, len(s.tools))
		for i, st := range s.tools {
			tools[i] = st.tool
		}
		s.mu.RUnlock()
		return &ListToolsResult{Tools: tools}, nil
	case "tools/call":
		callReq, ok := req.(*CallToolRequest)
		if !ok || callReq.Params == nil || callReq.Params.Name == "" {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing tool name"}
		}
		s.mu.RLock()
		var handler ToolHandler
		for _, st := range s.tools {
			if st.tool.Name == callReq.Params.Name {
				handler = st.handler
				break
			}
		}
		s.mu.RUnlock()
		if handler == nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf("unknown tool %q", callReq.Params.Name)}
		}
		return handler(ctx, callReq)
	case "resources/list":
		s.mu.RLock()
		out := make([]*Resource, len(s.resources))
		for i, sr := range s.resources {
			out[i] = sr.resource
		}
		s.mu.RUnlock()
		return &ListResourcesResult{Resources: out}, nil
	case "resources/templates/list":
		s.mu.RLock()
		out := make([]*ResourceTemplate, len(s.resourceTemplates))
		for i, rt := range s.resourceTemplates {
			out[i] = rt.template
		}
		s.mu.RUnlock()
		return map[string]any{"resourceTemplates": out}, nil
	case "resources/read":
		readReq, ok := req.(*ReadResourceRequest)
		if !ok || readReq.Params == nil || readReq.Params.URI == "" {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing resource URI"}
		}
		uri := readReq.Params.URI
		s.mu.RLock()
		var h ResourceHandler
		for _, sr := range s.resources {
			if sr.resource.URI == uri {
				h = sr.handler
				break
			}
		}
		if h == nil {
			for _, rt := range s.resourceTemplates {
				if matchURITemplate(rt.template.URITemplate, uri) {
					h = rt.handler
					break
				}
			}
		}
		s.mu.RUnlock()
		if h == nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "resource not found"}
		}
		return h(ctx, readReq)
	default:
		s.mu.RLock()
		ch, ok := s.customMethods[method]
		s.mu.RUnlock()
		if !ok {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: fmt.Sprintf("method not found: %q", method)}
		}
		return ch.invoke(ctx, ss, req.GetParams())
	}
}

func (s *Server) decodeRequest(ss *ServerSession, method string, raw json.RawMessage) (Request, error) {
	switch method {
	case "server/discover":
		var p ParamsBase
		if len(raw) > 0 && string(raw) != "null" {
			_ = json.Unmarshal(raw, &p)
		}
		if ss != nil && len(p.Meta) > 0 {
			ss.setInitMeta(p.Meta)
		}
		return serverRequest{params: raw, session: ss}, nil
	case "initialize":
		p := &InitializeParams{}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, p); err != nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
			}
		}
		if ss != nil && len(p.Meta) > 0 {
			ss.setInitMeta(p.Meta)
		}
		return serverRequest{params: p, session: ss}, nil
	case "tools/list":
		p := &ListToolsParams{}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, p); err != nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
			}
		}
		return serverRequest{params: p, session: ss}, nil
	case "tools/call":
		p := &wireCallToolParams{}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, p); err != nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
			}
		}
		return &CallToolRequest{Session: ss, Params: p}, nil
	case "resources/list":
		p := &ListResourcesParams{}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, p); err != nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
			}
		}
		return serverRequest{params: p, session: ss}, nil
	case "resources/read":
		p := &ReadResourceParams{}
		if len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, p); err != nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
			}
		}
		return &ReadResourceRequest{Session: ss, Params: p}, nil
	default:
		s.mu.RLock()
		ch, ok := s.customMethods[method]
		s.mu.RUnlock()
		if ok {
			p, err := ch.decode(raw)
			if err != nil {
				return nil, err
			}
			return serverRequest{params: p, session: ss}, nil
		}
		return serverRequest{params: raw, session: ss}, nil
	}
}

func (s *Server) handleNotification(ctx context.Context, ss *ServerSession, msg rpcMessage) {
	if msg.Method == "notifications/cancelled" && ss.conn != nil {
		var v struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(msg.Params, &v) == nil {
			ss.requestMu.Lock()
			cancel := ss.requests[string(v.RequestID)]
			ss.requestMu.Unlock()
			if cancel != nil {
				cancel()
			}
		}
		return
	}
	if msg.Method == "notifications/initialized" {
		ss.initialized.Store(true)
		if s.opts.InitializedHandler != nil {
			s.opts.InitializedHandler(ctx, &InitializedRequest{Session: ss})
		}
	}
}

func (s *Server) handleRequest(ctx context.Context, ss *ServerSession, msg rpcMessage) rpcMessage {
	req, err := s.decodeRequest(ss, msg.Method, msg.Params)
	if err != nil {
		return errorReply(msg.ID, err)
	}
	s.mu.RLock()
	mws := slices.Clone(s.middlewares)
	s.mu.RUnlock()
	h := MethodHandler(s.baseHandler)
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	res, err := h(ctx, msg.Method, req)
	if err != nil {
		return errorReply(msg.ID, err)
	}
	raw, err := json.Marshal(res)
	if err == nil && s.modernRequest(ss, msg) {
		raw, err = s.modernResult(msg.Method, raw)
	}
	if err != nil {
		return errorReply(msg.ID, err)
	}
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: raw}
}

func errorReply(id json.RawMessage, err error) rpcMessage {
	var jerr *jsonrpc.Error
	if errors.As(err, &jerr) && jerr != nil {
		return rpcMessage{JSONRPC: "2.0", ID: id, Error: jerr}
	}
	return rpcMessage{JSONRPC: "2.0", ID: id, Error: &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: err.Error()}}
}

type ServerSessionOptions struct{}

type ServerSession struct {
	server           *Server
	conn             Connection
	cancel           context.CancelFunc
	done             chan struct{}
	initialized      atomic.Bool
	modernDiscovered atomic.Bool
	httpVersion      string
	toolsChanged     chan struct{}
	requestMu        sync.Mutex
	requests         map[string]context.CancelFunc
	metaMu           sync.RWMutex
	initMeta         Meta
}

func (ss *ServerSession) setInitMeta(m Meta) {
	if len(m) == 0 {
		return
	}
	ss.metaMu.Lock()
	defer ss.metaMu.Unlock()
	if ss.initMeta == nil {
		ss.initMeta = make(Meta, len(m))
	}
	for k, v := range m {
		ss.initMeta[k] = v
	}
}

func (ss *ServerSession) InitMeta() Meta {
	if ss == nil {
		return nil
	}
	ss.metaMu.RLock()
	defer ss.metaMu.RUnlock()
	if len(ss.initMeta) == 0 {
		return nil
	}
	out := make(Meta, len(ss.initMeta))
	for k, v := range ss.initMeta {
		out[k] = v
	}
	return out
}

func (s *Server) Connect(ctx context.Context, t Transport, _ *ServerSessionOptions) (*ServerSession, error) {
	conn, err := t.Connect(ctx)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	ss := &ServerSession{
		server:       s,
		conn:         conn,
		cancel:       cancel,
		done:         make(chan struct{}),
		toolsChanged: make(chan struct{}, 1),
		requests:     map[string]context.CancelFunc{},
	}
	s.mu.Lock()
	s.sessions[ss] = struct{}{}
	s.mu.Unlock()
	go ss.notifyToolChanges(runCtx)
	go ss.loop(runCtx)
	return ss, nil
}

func (s *Server) Run(ctx context.Context, t Transport) error {
	ss, err := s.Connect(ctx, t, nil)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		_ = ss.Close()
		return nil
	case <-ss.done:
		return nil
	}
}

func (ss *ServerSession) notifyToolChanges(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ss.toolsChanged:
			if err := ss.conn.Write(ctx, rpcMessage{JSONRPC: "2.0", Method: "notifications/tools/list_changed"}); err != nil {
				return
			}
		}
	}
}

func (ss *ServerSession) loop(ctx context.Context) {
	var wg sync.WaitGroup
	defer func() {
		ss.server.mu.Lock()
		delete(ss.server.sessions, ss)
		ss.server.mu.Unlock()
		ss.cancel()
		wg.Wait()
		_ = ss.conn.Close()
		close(ss.done)
	}()
	for {
		msg, err := ss.conn.Read(ctx)
		if err != nil {
			return
		}
		if msg.isNotification() {
			ss.server.handleNotification(ctx, ss, msg)
			continue
		}
		if msg.isRequest() {
			requestCtx, cancel := context.WithCancel(ctx)
			key := string(msg.ID)
			ss.requestMu.Lock()
			if _, exists := ss.requests[key]; exists {
				ss.requestMu.Unlock()
				cancel()
				continue
			}
			ss.requests[key] = cancel
			ss.requestMu.Unlock()
			wg.Add(1)
			go func(m rpcMessage) {
				defer wg.Done()
				defer cancel()
				defer func() { ss.requestMu.Lock(); delete(ss.requests, key); ss.requestMu.Unlock() }()
				reply := ss.server.handleRequest(requestCtx, ss, m)
				if requestCtx.Err() != nil {
					return
				}
				if err := ss.conn.Write(ctx, reply); err == nil && reply.Error == nil && m.Method == "server/discover" {
					ss.initialized.Store(true)
				}
			}(msg)
		}
	}
}

func (ss *ServerSession) Close() error {
	if ss.cancel != nil {
		ss.cancel()
	}
	err := ss.conn.Close()
	if ss.done != nil {
		<-ss.done
	}
	return err
}

type ClientOptions struct{}

type ClientSessionOptions struct {
	ProtocolVersion string
}

type Client struct {
	impl          *Implementation
	opts          ClientOptions
	mu            sync.RWMutex
	customMethods map[string]struct{}
}

func NewClient(impl *Implementation, opts *ClientOptions) *Client {
	if impl == nil {
		impl = &Implementation{Name: "mcp-client", Version: "1.0.0"}
	}
	var o ClientOptions
	if opts != nil {
		o = *opts
	}
	return &Client{impl: impl, opts: o, customMethods: map[string]struct{}{}}
}

func AddSendingCustomMethod[P, R any](c *Client, method string) error {
	if method == "" {
		return errors.New("custom method name required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.customMethods[method] = struct{}{}
	return nil
}

type ClientSession struct {
	client    *Client
	conn      Connection
	initRes   *InitializeResult
	nextID    atomic.Int64
	mu        sync.Mutex
	pending   map[string]chan rpcMessage
	closed    chan struct{}
	closeErr  error
	closeOnce sync.Once
}

func (c *Client) Connect(ctx context.Context, t Transport, opts *ClientSessionOptions) (*ClientSession, error) {
	conn, err := t.Connect(ctx)
	if err != nil {
		return nil, err
	}
	cs := &ClientSession{
		client:  c,
		conn:    conn,
		pending: map[string]chan rpcMessage{},
		closed:  make(chan struct{}),
	}
	go cs.readLoop()

	ver := "2026-07-28"
	if opts != nil && opts.ProtocolVersion != "" {
		ver = opts.ProtocolVersion
	}
	if ver >= "2026-07-28" {
		var disc DiscoverResult
		err := cs.call(ctx, "server/discover", map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    ver,
				"io.modelcontextprotocol/clientInfo":         c.impl,
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		}, &disc)
		if err == nil {
			neg := ver
			if !slices.Contains(disc.SupportedVersions, ver) {
				neg = ""
				for _, sv := range supportedProtocolVersions {
					if slices.Contains(disc.SupportedVersions, sv) {
						neg = sv
						break
					}
				}
			}
			if neg >= "2026-07-28" {
				info := disc.ServerInfo
				if raw, ok := disc.Meta[serverInfoMetaKey]; ok {
					if b, e := json.Marshal(raw); e == nil {
						var v Implementation
						if json.Unmarshal(b, &v) == nil && v.Name != "" && v.Version != "" {
							info = &v
						}
					}
				}
				if info == nil {
					info = &Implementation{}
				}
				caps := disc.Capabilities
				if caps == nil {
					caps = &ServerCapabilities{}
				}
				cs.initRes = &InitializeResult{
					ProtocolVersion: neg,
					Capabilities:    caps,
					ServerInfo:      info,
					Instructions:    disc.Instructions,
				}
				return cs, nil
			}
		}
		ver = "2025-11-25"
	}

	var initRes InitializeResult
	err = cs.call(ctx, "initialize", &InitializeParams{
		ProtocolVersion: ver,
		Capabilities:    map[string]any{},
		ClientInfo:      c.impl,
	}, &initRes)
	if err != nil {
		_ = cs.Close()
		return nil, err
	}
	cs.initRes = &initRes
	if err := cs.notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		_ = cs.Close()
		return nil, err
	}
	return cs, nil
}

func (cs *ClientSession) readLoop() {
	ctx := context.Background()
	for {
		msg, err := cs.conn.Read(ctx)
		if err != nil {
			cs.failAll(err)
			return
		}
		if msg.isResponse() {
			key := string(msg.ID)
			cs.mu.Lock()
			ch, ok := cs.pending[key]
			if ok {
				delete(cs.pending, key)
			}
			cs.mu.Unlock()
			if ok {
				ch <- msg
			}
		} else if msg.isRequest() && msg.Method == "ping" {
			_ = cs.conn.Write(ctx, rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage(`{}`)})
		}
	}
}

func (cs *ClientSession) failAll(err error) {
	cs.mu.Lock()
	if cs.closeErr == nil {
		cs.closeErr = err
	}
	pending := cs.pending
	cs.pending = map[string]chan rpcMessage{}
	cs.mu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
	cs.closeOnce.Do(func() { close(cs.closed) })
}

func (cs *ClientSession) InitializeResult() *InitializeResult { return cs.initRes }

func (cs *ClientSession) notify(ctx context.Context, method string, params any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	return cs.conn.Write(ctx, rpcMessage{JSONRPC: "2.0", Method: method, Params: raw})
}

func (cs *ClientSession) cancelRequest(id json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cs.notify(ctx, "notifications/cancelled", map[string]any{"requestId": id, "reason": "request cancelled"})
	}()
	select {
	case <-done:
	case <-ctx.Done():
		_ = cs.conn.Close()
	}
}

func (cs *ClientSession) call(ctx context.Context, method string, params any, out any) error {
	id := cs.nextID.Add(1)
	rawID, _ := json.Marshal(id)
	key := string(rawID)
	var rawParams json.RawMessage
	if params != nil {
		rv := reflect.ValueOf(params)
		if rv.Kind() != reflect.Pointer || !rv.IsNil() {
			b, err := json.Marshal(params)
			if err != nil {
				return err
			}
			rawParams = b
		}
	}
	if len(rawParams) == 0 {
		rawParams = json.RawMessage(`{}`)
	}
	if cs.initRes != nil && cs.initRes.ProtocolVersion == modernProtocolVersion {
		var err error
		rawParams, err = modernRequestParams(rawParams, cs.client.impl)
		if err != nil {
			return err
		}
	}
	ch := make(chan rpcMessage, 1)
	cs.mu.Lock()
	select {
	case <-cs.closed:
		err := cs.closeErr
		cs.mu.Unlock()
		if err == nil {
			err = io.EOF
		}
		return err
	default:
	}
	cs.pending[key] = ch
	cs.mu.Unlock()

	if err := cs.conn.Write(ctx, rpcMessage{JSONRPC: "2.0", ID: rawID, Method: method, Params: rawParams}); err != nil {
		if ctx.Err() != nil && method != "initialize" && method != "server/discover" {
			cs.cancelRequest(rawID)
		}
		cs.mu.Lock()
		delete(cs.pending, key)
		cs.mu.Unlock()
		return err
	}
	select {
	case <-ctx.Done():
		cs.mu.Lock()
		delete(cs.pending, key)
		cs.mu.Unlock()
		if method != "initialize" && method != "server/discover" {
			cs.cancelRequest(rawID)
		}
		return ctx.Err()
	case reply, ok := <-ch:
		if !ok {
			cs.mu.Lock()
			err := cs.closeErr
			cs.mu.Unlock()
			if err == nil {
				err = io.EOF
			}
			return err
		}
		if reply.Error != nil {
			return reply.Error
		}
		if out == nil {
			return nil
		}
		if len(reply.Result) == 0 {
			return errors.New("empty JSON-RPC result")
		}
		return json.Unmarshal(reply.Result, out)
	}
}

func (cs *ClientSession) ListTools(ctx context.Context, params *ListToolsParams) (*ListToolsResult, error) {
	if params == nil {
		params = &ListToolsParams{}
	}
	var res ListToolsResult
	if err := cs.call(ctx, "tools/list", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (cs *ClientSession) Tools(ctx context.Context, params *ListToolsParams) iter.Seq2[*Tool, error] {
	return func(yield func(*Tool, error) bool) {
		cursor := ""
		if params != nil {
			cursor = params.Cursor
		}
		for {
			res, err := cs.ListTools(ctx, &ListToolsParams{Cursor: cursor})
			if err != nil {
				yield(nil, err)
				return
			}
			for _, t := range res.Tools {
				if !yield(t, nil) {
					return
				}
			}
			if res.NextCursor == "" {
				return
			}
			cursor = res.NextCursor
		}
	}
}

func (cs *ClientSession) CallTool(ctx context.Context, params *CallToolParams) (*CallToolResult, error) {
	if params == nil {
		return nil, errors.New("nil CallToolParams")
	}
	var res CallToolResult
	if err := cs.call(ctx, "tools/call", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (cs *ClientSession) ListResources(ctx context.Context, params *ListResourcesParams) (*ListResourcesResult, error) {
	if params == nil {
		params = &ListResourcesParams{}
	}
	var res ListResourcesResult
	if err := cs.call(ctx, "resources/list", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (cs *ClientSession) ReadResource(ctx context.Context, params *ReadResourceParams) (*ReadResourceResult, error) {
	if params == nil {
		return nil, errors.New("nil ReadResourceParams")
	}
	var res ReadResourceResult
	if err := cs.call(ctx, "resources/read", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func CallCustomMethod[P, R any](ctx context.Context, cs *ClientSession, method string, params P) (R, error) {
	var zero R
	cs.client.mu.RLock()
	_, ok := cs.client.customMethods[method]
	cs.client.mu.RUnlock()
	if !ok {
		return zero, fmt.Errorf("unregistered custom method %q", method)
	}
	var out R
	rt := reflect.TypeFor[R]()
	if rt != nil && rt.Kind() == reflect.Pointer {
		out = reflect.New(rt.Elem()).Interface().(R)
		if err := cs.call(ctx, method, params, out); err != nil {
			return zero, err
		}
		return out, nil
	}
	if err := cs.call(ctx, method, params, &out); err != nil {
		return zero, err
	}
	return out, nil
}

func (cs *ClientSession) Close() error {
	err := cs.conn.Close()
	cs.failAll(io.EOF)
	return err
}
