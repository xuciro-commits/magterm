// Package mcp provides a zero-dependency Model Context Protocol (MCP) server
// and client runtime supporting JSON-RPC 2.0 over stdio, child processes,
// in-memory channels, and Streamable HTTP (2024-11-05 through 2026-07-28).
package mcp

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
)

var supportedProtocolVersions = []string{
	"2026-07-28",
	"2025-11-25",
	"2025-06-18",
	"2024-11-05",
}

type Meta map[string]any

type ParamsBase struct {
	Meta Meta `json:"_meta,omitempty"`
}

type ResultBase struct {
	Meta Meta `json:"_meta,omitempty"`
}

type Cacheable struct {
	TTLMs      int    `json:"ttlMs"`
	CacheScope string `json:"cacheScope"`
}

func (c Cacheable) GetTTLMs() int         { return c.TTLMs }
func (c Cacheable) GetCacheScope() string { return c.CacheScope }

type Result any

type Request interface {
	GetParams() any
	GetSession() *ServerSession
}

type serverRequest struct {
	params  any
	session *ServerSession
}

func (r serverRequest) GetParams() any             { return r.params }
func (r serverRequest) GetSession() *ServerSession { return r.session }

type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

type ToolCapabilities struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

type ResourceCapabilities struct {
	Subscribe   bool `json:"subscribe,omitempty"`
	ListChanged bool `json:"listChanged,omitempty"`
}

type PromptCapabilities struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

type LoggingCapabilities struct{}

type ServerCapabilities struct {
	Experimental map[string]any        `json:"experimental,omitempty"`
	Extensions   map[string]any        `json:"extensions,omitempty"`
	Logging      *LoggingCapabilities  `json:"logging,omitempty"`
	Prompts      *PromptCapabilities   `json:"prompts,omitempty"`
	Resources    *ResourceCapabilities `json:"resources,omitempty"`
	Tools        *ToolCapabilities     `json:"tools,omitempty"`
}

func (c *ServerCapabilities) AddExtension(id string, settings map[string]any) {
	if c.Extensions == nil {
		c.Extensions = map[string]any{}
	}
	if settings == nil {
		settings = map[string]any{}
	}
	c.Extensions[id] = settings
}

func (c *ServerCapabilities) clone() *ServerCapabilities {
	if c == nil {
		return &ServerCapabilities{}
	}
	cp := *c
	if c.Extensions != nil {
		cp.Extensions = make(map[string]any, len(c.Extensions))
		for k, v := range c.Extensions {
			cp.Extensions[k] = v
		}
	}
	if c.Experimental != nil {
		cp.Experimental = make(map[string]any, len(c.Experimental))
		for k, v := range c.Experimental {
			cp.Experimental[k] = v
		}
	}
	return &cp
}

type InitializeParams struct {
	Meta            `json:"_meta,omitempty"`
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    map[string]any  `json:"capabilities"`
	ClientInfo      *Implementation `json:"clientInfo,omitempty"`
}

type InitializeResult struct {
	Meta            `json:"_meta,omitempty"`
	ProtocolVersion string              `json:"protocolVersion"`
	Capabilities    *ServerCapabilities `json:"capabilities"`
	ServerInfo      *Implementation     `json:"serverInfo"`
	Instructions    string              `json:"instructions,omitempty"`
}

type DiscoverResult struct {
	Meta       `json:"_meta,omitempty"`
	ResultType string `json:"resultType,omitempty"`
	Cacheable
	SupportedVersions []string            `json:"supportedVersions"`
	Capabilities      *ServerCapabilities `json:"capabilities"`
	ServerInfo        *Implementation     `json:"serverInfo,omitempty"`
	Instructions      string              `json:"instructions,omitempty"`
}

type InitializedRequest struct {
	Session *ServerSession
}

type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

type Tool struct {
	Meta         `json:"_meta,omitempty"`
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  any              `json:"inputSchema"`
	OutputSchema any              `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
}

type ListToolsParams struct {
	ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type ListToolsResult struct {
	ResultBase
	Tools      []*Tool `json:"tools"`
	NextCursor string  `json:"nextCursor,omitempty"`
}

type CallToolParams struct {
	ParamsBase
	Name      string `json:"name"`
	Arguments any    `json:"arguments,omitempty"`
}

type wireCallToolParams struct {
	Meta      Meta            `json:"_meta,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type CallToolRequest struct {
	Session *ServerSession
	Params  *wireCallToolParams
}

func (r *CallToolRequest) GetParams() any             { return r.Params }
func (r *CallToolRequest) GetSession() *ServerSession { return r.Session }

type Resource struct {
	Meta        `json:"_meta,omitempty"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
	Size        *int64 `json:"size,omitempty"`
}

type ResourceTemplate struct {
	Meta        `json:"_meta,omitempty"`
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

type ResourceContents struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     []byte `json:"blob,omitzero"`
	Meta     Meta   `json:"_meta,omitempty"`
}

type ListResourcesParams struct {
	ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type ListResourcesResult struct {
	ResultBase
	Cacheable
	Resources  []*Resource `json:"resources"`
	NextCursor string      `json:"nextCursor,omitempty"`
}

type ReadResourceParams struct {
	ParamsBase
	URI string `json:"uri"`
}

type ReadResourceRequest struct {
	Session *ServerSession
	Params  *ReadResourceParams
}

func (r *ReadResourceRequest) GetParams() any             { return r.Params }
func (r *ReadResourceRequest) GetSession() *ServerSession { return r.Session }

type ReadResourceResult struct {
	ResultBase
	Cacheable
	Contents []*ResourceContents `json:"contents"`
}

type Content interface {
	MarshalJSON() ([]byte, error)
	isContent()
}

type TextContent struct {
	Text string
	Meta Meta
}

func (*TextContent) isContent() {}
func (c *TextContent) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Meta Meta   `json:"_meta,omitempty"`
	}{Type: "text", Text: c.Text, Meta: c.Meta})
}

type ImageContent struct {
	Data     []byte
	MIMEType string
	Meta     Meta
}

func (*ImageContent) isContent() {}
func (c *ImageContent) MarshalJSON() ([]byte, error) {
	d := c.Data
	if d == nil {
		d = []byte{}
	}
	return json.Marshal(struct {
		Type     string `json:"type"`
		Data     []byte `json:"data"`
		MIMEType string `json:"mimeType"`
		Meta     Meta   `json:"_meta,omitempty"`
	}{Type: "image", Data: d, MIMEType: c.MIMEType, Meta: c.Meta})
}

type AudioContent struct {
	Data     []byte
	MIMEType string
	Meta     Meta
}

func (*AudioContent) isContent() {}
func (c *AudioContent) MarshalJSON() ([]byte, error) {
	d := c.Data
	if d == nil {
		d = []byte{}
	}
	return json.Marshal(struct {
		Type     string `json:"type"`
		Data     []byte `json:"data"`
		MIMEType string `json:"mimeType"`
		Meta     Meta   `json:"_meta,omitempty"`
	}{Type: "audio", Data: d, MIMEType: c.MIMEType, Meta: c.Meta})
}

type EmbeddedResource struct {
	Resource *ResourceContents
	Meta     Meta
}

func (*EmbeddedResource) isContent() {}
func (c *EmbeddedResource) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type     string            `json:"type"`
		Resource *ResourceContents `json:"resource"`
		Meta     Meta              `json:"_meta,omitempty"`
	}{Type: "resource", Resource: c.Resource, Meta: c.Meta})
}

type ResourceLink struct {
	URI         string
	Name        string
	Title       string
	Description string
	MIMEType    string
	Meta        Meta
}

func (*ResourceLink) isContent() {}
func (c *ResourceLink) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type        string `json:"type"`
		URI         string `json:"uri"`
		Name        string `json:"name"`
		Title       string `json:"title,omitempty"`
		Description string `json:"description,omitempty"`
		MIMEType    string `json:"mimeType,omitempty"`
		Meta        Meta   `json:"_meta,omitempty"`
	}{Type: "resource_link", URI: c.URI, Name: c.Name, Title: c.Title, Description: c.Description, MIMEType: c.MIMEType, Meta: c.Meta})
}

type wireContent struct {
	Type        string            `json:"type"`
	Text        string            `json:"text,omitempty"`
	MIMEType    string            `json:"mimeType,omitempty"`
	Data        []byte            `json:"data,omitempty"`
	Resource    *ResourceContents `json:"resource,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Name        string            `json:"name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Meta        Meta              `json:"_meta,omitempty"`
}

func decodeContent(raw json.RawMessage) (Content, error) {
	var w wireContent
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	switch w.Type {
	case "image":
		return &ImageContent{Data: w.Data, MIMEType: w.MIMEType, Meta: w.Meta}, nil
	case "audio":
		return &AudioContent{Data: w.Data, MIMEType: w.MIMEType, Meta: w.Meta}, nil
	case "resource":
		return &EmbeddedResource{Resource: w.Resource, Meta: w.Meta}, nil
	case "resource_link":
		return &ResourceLink{URI: w.URI, Name: w.Name, Title: w.Title, Description: w.Description, MIMEType: w.MIMEType, Meta: w.Meta}, nil
	default:
		return &TextContent{Text: w.Text, Meta: w.Meta}, nil
	}
}

type CallToolResult struct {
	Meta              Meta      `json:"_meta,omitempty"`
	Content           []Content `json:"content"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError,omitempty"`
}

// nilResult distinguishes an absent interface value from an intentionally
// empty object, false, zero, or explicitly encoded JSON value.
func nilResult(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map, reflect.Pointer, reflect.Slice, reflect.Interface, reflect.Chan, reflect.Func:
		return rv.IsNil()
	}
	return false
}

func (r *CallToolResult) MarshalJSON() ([]byte, error) {
	structured := r.StructuredContent
	if nilResult(structured) {
		structured = nil
	}
	content := r.Content
	if content == nil {
		content = []Content{}
	}
	return json.Marshal(struct {
		Meta              Meta      `json:"_meta,omitempty"`
		Content           []Content `json:"content"`
		StructuredContent any       `json:"structuredContent,omitempty"`
		IsError           bool      `json:"isError,omitempty"`
	}{
		Meta:              r.Meta,
		Content:           content,
		StructuredContent: structured,
		IsError:           r.IsError,
	})
}

func (r *CallToolResult) UnmarshalJSON(data []byte) error {
	var raw struct {
		Meta              Meta              `json:"_meta,omitempty"`
		Content           []json.RawMessage `json:"content"`
		StructuredContent any               `json:"structuredContent,omitempty"`
		IsError           bool              `json:"isError,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.Meta = raw.Meta
	r.StructuredContent = raw.StructuredContent
	r.IsError = raw.IsError
	r.Content = make([]Content, 0, len(raw.Content))
	for _, item := range raw.Content {
		c, err := decodeContent(item)
		if err != nil {
			return err
		}
		r.Content = append(r.Content, c)
	}
	return nil
}

// InputSchemaFor derives a dynamic operation's arguments schema from the
// same Go type that its handler decodes. It does not register an MCP tool.
func InputSchemaFor[T any]() map[string]any { return schemaForType(reflect.TypeFor[T]()) }

func schemaForType(t reflect.Type) map[string]any {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() == reflect.Interface {
		return map[string]any{"type": "object"}
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string"}
		}
		return map[string]any{"type": "array", "items": schemaForType(t.Elem())}
	case reflect.Map:
		if t.Elem().Kind() == reflect.Interface {
			return map[string]any{"type": "object"}
		}
		return map[string]any{"type": "object", "additionalProperties": schemaForType(t.Elem())}
	case reflect.Struct:
		props := map[string]any{}
		var req []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if !f.IsExported() && !(f.Anonymous && ft.Kind() == reflect.Struct) {
				continue
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			parts := strings.Split(tag, ",")
			name := parts[0]
			if name == "" {
				if f.Anonymous {
					sub := schemaForType(f.Type)
					if sp, ok := sub["properties"].(map[string]any); ok {
						for k, v := range sp {
							props[k] = v
						}
					}
					if required, ok := sub["required"].([]string); ok && f.Type.Kind() != reflect.Pointer {
						req = append(req, required...)
					}
					continue
				}
				name = f.Name
			}
			optional := f.Type.Kind() == reflect.Pointer || f.Type.Kind() == reflect.Slice || f.Type.Kind() == reflect.Map
			for _, opt := range parts[1:] {
				if opt == "omitempty" || opt == "omitzero" {
					optional = true
				}
			}
			fs := schemaForType(f.Type)
			if desc := f.Tag.Get("jsonschema"); desc != "" {
				fs["description"] = desc
			}
			props[name] = fs
			if !optional {
				req = append(req, name)
			}
		}
		out := map[string]any{
			"type":                 "object",
			"properties":           props,
			"additionalProperties": false,
		}
		if len(req) > 0 {
			out["required"] = req
		}
		return out
	default:
		return map[string]any{}
	}
}

func matchURITemplate(tmpl, uri string) bool {
	if _, err := url.Parse(uri); err != nil {
		return false
	}
	for {
		open := strings.IndexByte(tmpl, '{')
		if open < 0 {
			return tmpl == uri
		}
		if !strings.HasPrefix(uri, tmpl[:open]) {
			return false
		}
		uri = uri[open:]
		closeIdx := strings.IndexByte(tmpl[open:], '}')
		if closeIdx < 0 {
			return false
		}
		expr := tmpl[open+1 : open+closeIdx]
		rest := tmpl[open+closeIdx+1:]
		allowSlash := strings.HasPrefix(expr, "+")
		if rest == "" {
			if uri == "" {
				return false
			}
			return allowSlash || !strings.ContainsRune(uri, '/')
		}
		next := strings.Index(uri, rest[:minLen(rest)])
		if next <= 0 {
			return false
		}
		seg := uri[:next]
		if !allowSlash && strings.ContainsRune(seg, '/') {
			return false
		}
		uri = uri[next:]
		tmpl = rest
	}
}

func minLen(s string) int {
	if i := strings.IndexByte(s, '{'); i > 0 {
		return i
	}
	return len(s)
}
