package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

// A client can finish reading the complete response and close the request
// before the handler returns. That is not a failed response write.
type collabReceiptTestWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	short  bool
}

func (w *collabReceiptTestWriter) Write(b []byte) (int, error) {
	if w.short {
		return w.ResponseRecorder.Write(b[:len(b)-1])
	}
	n, err := w.ResponseRecorder.Write(b)
	w.cancel()
	return n, err
}

func TestCollabHTTPReceiptLateCancellationAndShortWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		short bool
		want  string
	}{
		{"cancel_after_full_response", false, "delivered"},
		{"short_response", true, "queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _ := openCollabTestEnv(t)
			p := reliabilityClient(t, st, "sender")
			g := engine.DefaultClientGrants()
			token, err := st.NewClientWithGrants(engine.Admin, "receiver", "main", g)
			if err != nil {
				t.Fatal(err)
			}
			recv := engine.Principal{Name: "receiver", Workspace: "main", Grants: g}
			w := st.TouchWorker(recv, engine.CollabTouchInput{SessionKey: "receipt_conn", Tool: "jobs"})
			_ = st.TouchWorker(p, engine.CollabTouchInput{SessionKey: "sender_conn", Tool: "jobs"})
			msg, _, err := st.SendCollabMessage(p, "sender_conn", engine.CollabSendSpec{To: w.ID, Kind: "question", Body: "automatic receipt regression"})
			if err != nil {
				t.Fatal(err)
			}
			adminToken, err := st.AdminToken()
			if err != nil {
				t.Fatal(err)
			}
			h := Server{Store: st, AdminToken: adminToken}.Handler()
			request := func(ctx context.Context, tool, body string) *http.Request {
				req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18780/api/v1/tools/"+tool, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set(workerSessionHeader, "receipt_conn")
				return req
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rec := &collabReceiptTestWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel, short: tc.short}
			h.ServeHTTP(rec, request(ctx, "exec", `{"capability":"collab","operation":"inbox","arguments":{}}`))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), msg.Body) {
				t.Fatalf("response: %d %s", rec.Code, rec.Body.String())
			}
			state := reliabilityState(t, st, msg.ID)
			if state.State != tc.want {
				t.Fatalf("after write: got %s want %s", state.State, tc.want)
			}
			next := httptest.NewRecorder()
			h.ServeHTTP(next, request(context.Background(), "jobs", `{}`))
			if tc.short {
				if !strings.Contains(next.Body.String(), msg.Body) {
					t.Fatal("failed response was not redelivered")
				}
			} else {
				if strings.Contains(next.Body.String(), msg.Body) {
					t.Fatal("completed response was redelivered")
				}
				state = reliabilityState(t, st, msg.ID)
				if state.State != "delivered" || state.AckRequired || !state.TransportSeen {
					t.Fatalf("automatic causal receipt not recorded: %+v", state)
				}
			}
		})
	}
}
