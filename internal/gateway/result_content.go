package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const (
	maxTypedBytes                = 4 << 20
	StructuredTextMirrorMaxBytes = 2048
)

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

func applyTypedBytes(jobID string, stdout, stderr []byte, rep *ToolReply, encoding string) error {
	if len(stdout)+len(stderr) > maxTypedBytes {
		return engine.WithEffect(errors.New("typed output exceeds 4 MiB or was truncated; use base64 io slices or resize the output"), engine.EffectUnknown)
	}
	if len(stdout) == 0 {
		return engine.WithEffect(errors.New("typed output has empty stdout"), engine.EffectUnknown)
	}
	if len(stderr) > 0 {
		rep.Text += "\n[stderr]\n" + strings.ToValidUTF8(string(stderr), "\ufffd")
	}
	data := stdout
	mime := http.DetectContentType(data)
	dimMeta := ""
	switch encoding {
	case "image":
		w, h, format, ok := decodeImageHeader(data)
		if !ok || w <= 0 || h <= 0 || int64(w)*int64(h) > 40000000 {
			return engine.WithEffect(errors.New("invalid or oversized PNG/JPEG/GIF image"), engine.EffectUnknown)
		}
		mime = "image/" + format
		dimMeta = fmt.Sprintf(", %dx%d", w, h)
		rep.Contents = []ReplyContent{{Type: "image", MIMEType: mime, Data: data}}
	case "audio":
		if !strings.HasPrefix(mime, "audio/") {
			return engine.WithEffect(errors.New("stdout is not recognized audio"), engine.EffectUnknown)
		}
		rep.Contents = []ReplyContent{{Type: "audio", MIMEType: mime, Data: data}}
	case "resource":
		rep.Contents = []ReplyContent{{Type: "resource", Resource: &mcp.ResourceContents{URI: "magterm://job/" + jobID + "/stdout", MIMEType: mime, Blob: data}}}
	case "resource_link":
		var link struct {
			URI      string `json:"uri"`
			Name     string `json:"name"`
			MIMEType string `json:"mimeType"`
		}
		if json.Unmarshal(data, &link) != nil {
			return engine.WithEffect(errors.New("resource_link expects a JSON object with uri, name, optional mimeType"), engine.EffectUnknown)
		}
		u, e := url.Parse(link.URI)
		if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || link.Name == "" || len(link.URI) > 4096 || len(link.Name) > 256 {
			return engine.WithEffect(errors.New("resource_link requires an explicit HTTPS URI and name; no URL is fetched"), engine.EffectUnknown)
		}
		rep.Contents = []ReplyContent{{Type: "resource_link", URI: link.URI, Name: link.Name, MIMEType: link.MIMEType}}
		rep.Text += "\n" + link.Name + ": " + link.URI
	case "json":
		var value map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if !json.Valid(data) || dec.Decode(&value) != nil || value == nil {
			return engine.WithEffect(errors.New("json encoding requires one valid JSON object"), engine.EffectUnknown)
		}
		rep.Structured = value
		rep.SyntheticStructured = false
		rep.Text += "\n" + string(data)
	}
	if len(rep.Contents) > 0 {
		rep.Text += fmt.Sprintf("\n%s output: %d bytes (%s%s). Native MCP payload included.", encoding, len(data), mime, dimMeta)
	}
	return nil
}

func typedReply(s *engine.Store, p engine.Principal, j engine.Job, header, encoding string) (ToolReply, error) {
	rep := ToolReply{Text: header, Effect: j.Effect, IsError: !j.Active() && j.State != "succeeded", ProcessExit: j.ExitCode}
	if j.Persistent || j.Mode != "exec" {
		return rep, engine.WithEffect(errors.New("typed output requires a non-PTY exec job"), engine.EffectNone)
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
	if j.Truncated || sl.More {
		return rep, engine.WithEffect(errors.New("typed output exceeds 4 MiB or was truncated; use base64 io slices or resize the output"), engine.EffectUnknown)
	}
	if err := applyTypedBytes(j.ID, sl.Stdout, sl.Stderr, &rep, encoding); err != nil {
		return rep, err
	}
	return rep, nil
}

// normalizeRemoteEndpointReply restores authoritative ProcessExit from an
// authenticated remote endpoint job header on older agents (e.g. v1.2.11) that
// predate the process_exit JSON field, so known non-zero process exits are not
// misreported as MCP transport/argument errors.
func normalizeRemoteEndpointReply(rep *ToolReply) {
	if rep == nil || rep.ProcessExit != nil {
		return
	}
	first := statusHeaderLine(rep.Text)
	var hasJob, hasCursor bool
	var state string
	var exitCode *int
	for _, f := range strings.Fields(first) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "job", "id":
			hasJob = v != ""
		case "next_cursor":
			hasCursor = v != ""
		case "state":
			state = v
		case "exit":
			if n, e := strconv.Atoi(v); e == nil && n >= 0 {
				exitCode = &n
			}
		}
	}
	if hasJob && hasCursor && exitCode != nil && (state == "failed" || state == "succeeded") {
		rep.ProcessExit = exitCode
		if *exitCode != 0 && rep.Effect == "" {
			rep.Effect = engine.EffectUnknown
		}
	}
}

func parseRemoteEndpointJobHeader(text string) (jobID, state string, exitCode *int) {
	first := statusHeaderLine(text)
	for _, f := range strings.Fields(first) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "job", "id":
			if jobID == "" {
				jobID = v
			}
		case "state":
			state = v
		case "exit":
			if n, e := strconv.Atoi(v); e == nil {
				exitCode = &n
			}
		}
	}
	return
}

// materializeRemoteTypedReply delivers lossless native MCP image/audio/resource/JSON
// payloads from remote relay endpoints (including older v1.2.11 agents) by reading
// base64 stream chunks from /api/v1/jobs/{id}/output?encoding=base64.
func materializeRemoteTypedReply(ctx context.Context, remote Remote, tool string, cleanedRaw json.RawMessage, rep ToolReply) (ToolReply, error) {
	if tool != "exec" && tool != "io" {
		return rep, nil
	}
	var req struct {
		Encoding  string `json:"encoding"`
		PTY       bool   `json:"pty"`
		KeepStdin bool   `json:"keep_stdin"`
	}
	if json.Unmarshal(cleanedRaw, &req) != nil || (!typedEncoding(req.Encoding) && !strings.EqualFold(req.Encoding, "base64")) {
		return rep, nil
	}
	if strings.EqualFold(req.Encoding, "base64") && strings.Contains(rep.Text, "stdout_base64=") {
		return rep, nil
	}
	if typedEncoding(req.Encoding) && (req.PTY || req.KeepStdin) {
		return ToolReply{}, engine.WithEffect(errors.New("typed output requires non-PTY exec"), engine.EffectNone)
	}
	jobID, state, exitCode := parseRemoteEndpointJobHeader(rep.Text)
	if jobID == "" {
		return rep, nil
	}
	hdr := statusHeaderLine(rep.Text)
	if state == "running" || state == "starting" {
		if typedEncoding(req.Encoding) {
			return ToolReply{Text: hdr + "\nTyped output pending; call io with the same job id and encoding after completion (cursor 0).", Effect: rep.Effect}, nil
		}
		return rep, nil
	}
	if rep.IsError || (exitCode != nil && *exitCode != 0) || (state != "" && state != "succeeded") {
		return rep, nil
	}
	var buf bytes.Buffer
	var cur int64
	for {
		path := fmt.Sprintf("/api/v1/jobs/%s/output?cursor=%d&encoding=base64", url.PathEscape(jobID), cur)
		rawChunk, err := remote.Request(ctx, "GET", path, nil)
		if err != nil {
			return rep, err
		}
		var chunk struct {
			StdoutBase64 string `json:"stdout_base64"`
			NextCursor   int64  `json:"next_cursor"`
			More         bool   `json:"more"`
			Job          struct {
				Truncated bool `json:"truncated"`
			} `json:"job"`
		}
		if err := json.Unmarshal(rawChunk, &chunk); err != nil {
			return rep, engine.WithEffect(err, engine.EffectUnknown)
		}
		if chunk.Job.Truncated {
			return rep, engine.WithEffect(errors.New("typed output exceeds 4 MiB or was truncated; use base64 io slices or resize the output"), engine.EffectUnknown)
		}
		if chunk.StdoutBase64 != "" {
			decoded, err := base64.StdEncoding.DecodeString(chunk.StdoutBase64)
			if err != nil {
				return rep, engine.WithEffect(err, engine.EffectUnknown)
			}
			if buf.Len()+len(decoded) > maxTypedBytes {
				return rep, engine.WithEffect(errors.New("typed output exceeds 4 MiB or was truncated; use base64 io slices or resize the output"), engine.EffectUnknown)
			}
			buf.Write(decoded)
		}
		if !chunk.More || chunk.NextCursor <= cur {
			break
		}
		cur = chunk.NextCursor
	}
	if strings.EqualFold(req.Encoding, "base64") {
		return ToolReply{
			Text:        hdr + "\nstdout_base64=" + base64.StdEncoding.EncodeToString(buf.Bytes()),
			Effect:      rep.Effect,
			ProcessExit: rep.ProcessExit,
		}, nil
	}
	outRep := ToolReply{Text: hdr, Effect: rep.Effect, ProcessExit: rep.ProcessExit}
	if err := applyTypedBytes(jobID, buf.Bytes(), nil, &outRep, req.Encoding); err != nil {
		return outRep, err
	}
	return outRep, nil
}

func classifyToolDispatchError(err error) ToolReply {
	if err == nil {
		return ToolReply{}
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	ef := engine.ErrorEffect(err)
	kind := "invalid_argument"
	switch {
	case ef == engine.EffectUnknown:
		kind = "execution_outcome_unknown"
	case errors.Is(err, engine.ErrDenied) ||
		strings.Contains(msg, "超出授权工作区范围") ||
		strings.Contains(low, "pty denied") ||
		strings.Contains(msg, "会话身份未绑定") ||
		strings.Contains(msg, "紧急停止") ||
		strings.Contains(msg, "暂停"):
		kind = "policy_denied"
		if ef == "" {
			ef = engine.EffectNone
		}
	case strings.Contains(msg, "可用桌面") ||
		strings.Contains(msg, "权限未就绪") ||
		strings.Contains(msg, "未开启辅助功能") ||
		strings.Contains(msg, "未开启屏幕录制"):
		kind = "permission_missing"
		if ef == "" {
			ef = engine.EffectNone
		}
	case strings.Contains(msg, "无法打开现场窗口") ||
		strings.Contains(msg, "不支持") ||
		strings.Contains(low, "unsupported"):
		kind = "unsupported"
		if ef == "" {
			ef = engine.EffectNone
		}
	case strings.Contains(low, "connection refused") ||
		strings.Contains(low, "offline") ||
		strings.Contains(msg, "不在线") ||
		strings.Contains(msg, "未连接") ||
		strings.Contains(low, "no such host") ||
		strings.Contains(low, "network is unreachable"):
		if ef == "" {
			ef = engine.EffectNone
		}
		if ef == engine.EffectNone {
			kind = "transport_unavailable"
		} else {
			kind = "execution_outcome_unknown"
		}
	default:
		if ef == "" {
			if strings.Contains(low, "unknown field") ||
				strings.Contains(low, "invalid ") ||
				strings.Contains(low, "must be") ||
				strings.Contains(low, "requires ") ||
				strings.Contains(low, "conflicting ") ||
				strings.Contains(low, "unknown ") {
				ef = engine.EffectNone
				kind = "invalid_argument"
			} else {
				ef = engine.EffectUnknown
				kind = "execution_outcome_unknown"
			}
		}
	}
	return ToolReply{
		Text:                msg,
		IsError:             true,
		Effect:              ef,
		Structured:          map[string]any{"error_kind": kind},
		SyntheticStructured: true,
	}
}

func detectProcessPermissionHint(text string) string {
	low := strings.ToLower(text)
	if strings.Contains(text, "(-1728)") ||
		strings.Contains(text, "(-1743)") ||
		strings.Contains(text, "(-25211)") ||
		strings.Contains(low, "not authorized to send apple events") ||
		strings.Contains(low, "assistive access") ||
		strings.Contains(low, "could not create image from display") {
		return "[ax.help] 检测到目标设备系统桌面/辅助功能/屏幕录制权限拒绝；请通过 nodes() 核查授权状态或由主人在「我的电脑」点击申请授权（进程已运行，重试前请先确认前置步骤副作用）"
	}
	return ""
}

func hasNonSyntheticControlKeys(st map[string]any) bool {
	for k := range st {
		switch k {
		case "process_exit", "effect", "text", "node":
		default:
			return true
		}
	}
	return false
}

// Count the content presented at the MCP result boundary, not model token
// usage or transport framing. Binary payloads are counted without base64 copies.
func measureRouteCompletion(rep ToolReply, err error, args int, discovery bool) engine.RouteCompletion {
	c := engine.RouteCompletion{ArgumentBytes: args, Discovery: discovery, Failed: err != nil || rep.IsError}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			c.RPCErrorBytes = len(err.Error())
			return c
		}
		rep = classifyToolDispatchError(err)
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
	var permHint string
	if r.IsError && r.ProcessExit != nil && *r.ProcessExit > 0 {
		state, _ := traceReplyOutcome("", r)
		if state == "failed" {
			toolError = false
			permHint = detectProcessPermissionHint(r.Text)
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
	if permHint != "" {
		r.Text += "\n" + permHint
		if r.Structured != nil {
			r.Structured["hint_kind"] = "os_permission_denied"
		}
	}
	// Endpoints may omit effect on successful process completion. Expose the
	// authoritative exit independently of effect; preserve typed JSON payloads.
	if r.ProcessExit != nil && *r.ProcessExit >= 0 && r.Structured == nil {
		r.Structured = map[string]any{"process_exit": *r.ProcessExit}
	}
	if synthesized && r.Structured != nil {
		hasCtrl := hasNonSyntheticControlKeys(r.Structured)
		// Native media/resource items (#41) and large text streams (#39) must
		// not emit a synthetic structuredContent wrapper when no control metadata
		// is attached: omitting structuredContent prevents structured-first hosts
		// from hiding native ImageContent/AudioContent while eliminating 2x stdout
		// duplication on multi-kilobyte process outputs across all hosts.
		if (!toolError && len(r.Contents) > 0 && !hasCtrl) || (len(r.Text) > StructuredTextMirrorMaxBytes && !hasCtrl) {
			r.Structured = nil
		} else {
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
	}
	var structured any
	if r.Structured != nil {
		structured = r.Structured
	}
	out := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: r.Text}}, IsError: toolError, StructuredContent: structured}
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
