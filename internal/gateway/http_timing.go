package gateway

import (
	"context"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"time"
)

// HTTPCallTiming records milestones on one bridge dispatch, not on the host
// or model. -1 means the milestone was not observed (including old gateways).
// No request contents, URLs, identifiers or credentials are retained.
type HTTPCallTiming struct {
	ConnUs, WriteUs, FirstByteUs, HeadersUs, BodyUs, GatewayUs int64
}
type httpTimingKey struct{}
type HTTPCallClock struct {
	start                                      time.Time
	conn, write, first, headers, body, gateway atomic.Int64
}

const gatewayTimingHeader = "X-Magterm-Dispatch-Us"

func WithHTTPCallClock(ctx context.Context) (context.Context, *HTTPCallClock) {
	c := &HTTPCallClock{start: time.Now()}
	ctx = context.WithValue(ctx, httpTimingKey{}, c)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { c.mark(&c.conn) },
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				c.mark(&c.write)
			}
		},
		GotFirstResponseByte: func() { c.mark(&c.first) },
	}), c
}
func (c *HTTPCallClock) mark(v *atomic.Int64) {
	v.CompareAndSwap(0, time.Since(c.start).Microseconds()+1)
}
func (c *HTTPCallClock) Snapshot() HTTPCallTiming {
	if c == nil {
		return HTTPCallTiming{-1, -1, -1, -1, -1, -1}
	}
	return HTTPCallTiming{c.conn.Load() - 1, c.write.Load() - 1, c.first.Load() - 1, c.headers.Load() - 1, c.body.Load() - 1, c.gateway.Load() - 1}
}
func (c *HTTPCallClock) receivedHeaders(raw string) {
	c.mark(&c.headers)
	if n, e := strconv.ParseInt(raw, 10, 64); e == nil && n >= 0 && n <= int64(24*time.Hour/time.Microsecond) {
		c.gateway.CompareAndSwap(0, n+1)
	}
}
