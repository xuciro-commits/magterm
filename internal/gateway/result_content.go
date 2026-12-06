package gateway

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const maxTypedBytes = 4 << 20

type ReplyContent struct {
	Type     string                `json:"type"`
	MIMEType string                `json:"mimeType,omitempty"`
	Data     []byte                `json:"data,omitempty"`
	Resource *mcp.ResourceContents `json:"resource,omitempty"`
	URI      string                `json:"uri,omitempty"`
	Name     string                `json:"name,omitempty"`
}

func typedEncoding(s string) bool {
	switch s {
	case "image", "audio", "resource", "resource_link", "json":
		return true
	}
	return false
}
func typedReply(s *engine.Store, p engine.Principal, j engine.Job, header, encoding string) (ToolReply, error) {
	rep := ToolReply{Text: header, Effect: j.Effect, IsError: !j.Active() && j.State != "succeeded", ProcessExit: j.ExitCode}
	if j.Persistent || j.Mode != "exec" {
		return rep, errors.New("typed output requires a non-PTY exec job")
	}
	if j.Active() {
		rep.Text += "\nTyped output pending; call io with the same job id and encoding after completion (cursor 0)."
		return rep, nil
	}
	if rep.IsError {
		return rep, nil
	}
	j, sl, err := s.ReadJobStream(p, j.ID, 0, maxTypedBytes+1, "all")
	if err != nil {
		return rep, err
	}
	if j.Truncated || sl.More || len(sl.Stdout)+len(sl.Stderr) > maxTypedBytes {
		return rep, errors.New("typed output exceeds 4 MiB or was truncated; use base64 io slices or resize the output")
	}
	if len(sl.Stdout) == 0 {
		return rep, errors.New("typed output has empty stdout")
	}
	if len(sl.Stderr) > 0 {
		rep.Text += "\n[stderr]\n" + safeUTF8Window(sl.Stderr, j, sl.Cursor)
	}
	data := sl.Stdout
	mime := http.DetectContentType(data)
	switch encoding {
	case "image":
		w, h, format, ok := decodeImageHeader(data)
		if !ok || w <= 0 || h <= 0 || int64(w)*int64(h) > 40000000 {
			return rep, errors.New("invalid or oversized PNG/JPEG/GIF image")
		}
		mime = "image/" + format
		rep.Contents = []ReplyContent{{Type: "image", MIMEType: mime, Data: data}}
	case "audio":
		if !strings.HasPrefix(mime, "audio/") {
			return rep, errors.New("stdout is not recognized audio")
		}
		rep.Contents = []ReplyContent{{Type: "audio", MIMEType: mime, Data: data}}
	case "resource":
		rep.Contents = []ReplyContent{{Type: "resource", Resource: &mcp.ResourceContents{URI: "magterm://job/" + j.ID + "/stdout", MIMEType: mime, Blob: data}}}
	case "resource_link":
		var link struct {
			URI      string `json:"uri"`
			Name     string `json:"name"`
			MIMEType string `json:"mimeType"`
		}
		if json.Unmarshal(data, &link) != nil {
			return rep, errors.New("resource_link expects a JSON object with uri, name, optional mimeType")
		}
		u, e := url.Parse(link.URI)
		if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || link.Name == "" || len(link.URI) > 4096 || len(link.Name) > 256 {
			return rep, errors.New("resource_link requires an explicit HTTPS URI and name; no URL is fetched")
		}
		rep.Contents = []ReplyContent{{Type: "resource_link", URI: link.URI, Name: link.Name, MIMEType: link.MIMEType}}
		rep.Text += "\n" + link.Name + ": " + link.URI
	case "json":
		var value map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if !json.Valid(data) || dec.Decode(&value) != nil || value == nil {
			return rep, errors.New("json encoding requires one valid JSON object")
		}
		rep.Structured = value
		rep.Text += "\n" + string(data)
	}
	if len(rep.Contents) > 0 {
		rep.Text += fmt.Sprintf("\n%s output: %d bytes (%s). Native MCP payload included; model receipt unknown. If payload is not visible, report the limitation.", encoding, len(data), mime)
	}
	return rep, nil
}

// Count the content presented at the MCP result boundary, not model token
// usage or transport framing. Binary payloads are counted without base64 copies.
func measureRouteCompletion(rep ToolReply, err error, args int, discovery bool) engine.RouteCompletion {
	c := engine.RouteCompletion{ArgumentBytes: args, Discovery: discovery, Failed: err != nil || rep.IsError}
	if err != nil {
		ef := engine.ErrorEffect(err)
		if ef == "" {
			c.RPCErrorBytes = len(err.Error())
			return c
		}
		rep = ToolReply{Text: err.Error(), IsError: true, Effect: ef}
	}
	result := rep.MCPResult()
	c.Failed = c.Failed || result.IsError
	for _, part := range result.Content {
		switch x := part.(type) {
		case *mcp.TextContent:
			if x != nil {
				c.TextBytes += len(x.Text)
			}
		case *mcp.ImageContent:
			if x != nil {
				c.BinaryBytes += len(x.Data)
			}
		case *mcp.AudioContent:
			if x != nil {
				c.BinaryBytes += len(x.Data)
			}
		case *mcp.EmbeddedResource:
			if x != nil && x.Resource != nil {
				c.TextBytes += len(x.Resource.Text)
				c.BinaryBytes += len(x.Resource.Blob)
				c.LinkBytes += len(x.Resource.URI)
			}
		case *mcp.ResourceLink:
			if x != nil {
				c.LinkBytes += len(x.URI) + len(x.Name) + len(x.Title) + len(x.Description) + len(x.MIMEType)
			}
		default:
			c.MeasurementIncomplete = true
		}
	}
	if result.StructuredContent != nil {
		b, e := json.Marshal(result.StructuredContent)
		if e != nil {
			c.MeasurementIncomplete = true
		} else {
			c.StructuredBytes = len(b)
		}
	}
	return c
}

func (r ToolReply) MCPResult() *mcp.CallToolResult {
	if r.Native != nil {
		return r.Native
	}
	// A process result and a tool transport failure are different things.
	// Keep internal execution failure flags for workflow gates, but never make
	// the host throw away a known ordinary nonzero exit as a failed MCP call.
	// Only an authoritative ProcessExit can establish this; a printed exit=...
	// from stdout or an external MCP tool is not evidence.
	synthesized := r.Structured == nil || r.SyntheticStructured
	toolError := r.IsError
	if r.IsError && r.ProcessExit != nil && *r.ProcessExit > 0 {
		state, _ := traceReplyOutcome("", r)
		if state == "failed" {
			toolError = false
		}
	}
	if r.Effect == engine.EffectNone || r.Effect == engine.EffectUnknown {
		// Effect describes possible external changes, not whether a known
		// execution result was returned. Preserve it for machine readers;
		// only failed calls need the textual retry warning.
		if r.IsError {
			r.Text += "\neffect=" + string(r.Effect)
			if r.Effect == engine.EffectUnknown {
				if r.ProcessExit != nil && *r.ProcessExit >= 0 {
					r.Text += " — process exit is known; verify external effects before replaying"
				} else {
					r.Text += " — inspect jobs/io before retrying; do not replay blindly"
				}
			}
		}
		st := map[string]any{}
		for k, v := range r.Structured {
			st[k] = v
		}
		st["effect"] = string(r.Effect)
		if r.ProcessExit != nil && *r.ProcessExit >= 0 && (r.IsError || synthesized) {
			st["process_exit"] = *r.ProcessExit
		}
		r.Structured = st
	}
	// Endpoints may omit effect on successful process completion. Expose the
	// authoritative exit independently of effect; preserve typed JSON payloads.
	if r.ProcessExit != nil && *r.ProcessExit >= 0 && r.Structured == nil {
		r.Structured = map[string]any{"process_exit": *r.ProcessExit}
	}
	if synthesized && r.Structured != nil {
		// The reply can have received generated control metadata before this
		// boundary (e.g. a live IO reminder). Keep that metadata and the
		// authoritative exit while preserving real business JSON unchanged.
		st := make(map[string]any, len(r.Structured)+2)
		for k, v := range r.Structured {
			st[k] = v
		}
		if r.ProcessExit != nil && *r.ProcessExit >= 0 {
			st["process_exit"] = *r.ProcessExit
		}
		st["text"] = r.Text
		r.Structured = st
	}
	out := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: r.Text}}, IsError: toolError, StructuredContent: r.Structured}
	for _, c := range r.Contents {
		switch c.Type {
		case "image":
			out.Content = append(out.Content, &mcp.ImageContent{Data: c.Data, MIMEType: c.MIMEType})
		case "audio":
			out.Content = append(out.Content, &mcp.AudioContent{Data: c.Data, MIMEType: c.MIMEType})
		case "resource":
			if c.Resource != nil {
				out.Content = append(out.Content, &mcp.EmbeddedResource{Resource: c.Resource})
			}
		case "resource_link":
			out.Content = append(out.Content, &mcp.ResourceLink{URI: c.URI, Name: c.Name, MIMEType: c.MIMEType})
		}
	}
	return out
}

func decodeImageHeader(b []byte) (int, int, string, bool) {
	if len(b) >= 24 && string(b[:8]) == "\x89PNG\r\n\x1a\n" && string(b[12:16]) == "IHDR" {
		w := int(binary.BigEndian.Uint32(b[16:20]))
		h := int(binary.BigEndian.Uint32(b[20:24]))
		return w, h, "png", true
	}
	if len(b) >= 10 && (string(b[:6]) == "GIF87a" || string(b[:6]) == "GIF89a") {
		w := int(binary.LittleEndian.Uint16(b[6:8]))
		h := int(binary.LittleEndian.Uint16(b[8:10]))
		return w, h, "gif", true
	}
	if len(b) >= 4 && b[0] == 0xFF && b[1] == 0xD8 {
		i := 2
		for i+1 < len(b) {
			if b[i] != 0xFF {
				return 0, 0, "", false
			}
			for i < len(b) && b[i] == 0xFF {
				i++
			}
			if i >= len(b) {
				break
			}
			marker := b[i]
			i++
			if marker == 0xD9 || marker == 0xDA {
				break
			}
			if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
				continue
			}
			if i+2 > len(b) {
				return 0, 0, "", false
			}
			segLen := int(binary.BigEndian.Uint16(b[i : i+2]))
			if segLen < 2 || i+segLen > len(b) {
				return 0, 0, "", false
			}
			if (marker >= 0xC0 && marker <= 0xC3) || (marker >= 0xC5 && marker <= 0xC7) || (marker >= 0xC9 && marker <= 0xCB) || (marker >= 0xCD && marker <= 0xCF) {
				if segLen < 7 {
					return 0, 0, "", false
				}
				h := int(binary.BigEndian.Uint16(b[i+3 : i+5]))
				w := int(binary.BigEndian.Uint16(b[i+5 : i+7]))
				return w, h, "jpeg", true
			}
			i += segLen
		}
	}
	return 0, 0, "", false
}
