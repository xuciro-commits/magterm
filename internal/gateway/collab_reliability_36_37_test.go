package gateway

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

type brokenDropResponseWriter struct {
	hdr http.Header
}

func (w *brokenDropResponseWriter) Header() http.Header {
	if w.hdr == nil {
		w.hdr = http.Header{}
	}
	return w.hdr
}

func (w *brokenDropResponseWriter) WriteHeader(int) {}

func (w *brokenDropResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated host transport dropped response body")
}

func TestIssue36_DroppedTransportRedeliversAnd40sReadDoesNotDuplicate(t *testing.T) {
	t.Run("DroppedHTTPResponseRollsBackAndRedeliversOnNextCall", func(t *testing.T) {
		st, _ := openCollabTestEnv(t)
		adminTok, err := st.AdminToken()
		if err != nil {
			t.Fatal(err)
		}
		g := engine.DefaultClientGrants()
		sendTok, err := st.NewClientWithGrants(engine.Admin, "claude", "main", g)
		if err != nil {
			t.Fatal(err)
		}
		recvTok, err := st.NewClientWithGrants(engine.Admin, "gemini", "main", g)
		if err != nil {
			t.Fatal(err)
		}
		pSend := engine.Principal{Name: "claude", Workspace: "main", Grants: g}
		pRecv := engine.Principal{Name: "gemini", Workspace: "main", Grants: g}
		h := Server{Store: st, AdminToken: adminTok}.Handler()

		// Register receiver worker gemini#1.
		w0 := st.TouchWorker(pRecv, engine.CollabTouchInput{SessionKey: "conn_recv_1", Tool: "jobs"})
		_ = st.TouchWorker(pSend, engine.CollabTouchInput{SessionKey: "conn_send_1", Tool: "jobs"})
		_ = sendTok

		msg, _, err := st.SendCollabMessage(pSend, "conn_send_1", engine.CollabSendSpec{
			To:   w0.ID,
			Kind: "question",
			Body: "请核对跨端协议版本",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Call 1: Host connection drops while gateway writes response body -> must abort delivery back to queued.
		req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18780/api/v1/tools/jobs", strings.NewReader(`{}`))
		req1.Header.Set("Authorization", "Bearer "+recvTok)
		req1.Header.Set(workerSessionHeader, "conn_recv_1")
		h.ServeHTTP(&brokenDropResponseWriter{}, req1)

		var stateAfterDrop string
		if err := st.DB.QueryRow(`SELECT state FROM collab_messages WHERE id=?`, msg.ID).Scan(&stateAfterDrop); err != nil {
			t.Fatal(err)
		}
		if stateAfterDrop != "queued" {
			t.Fatalf("expected dropped response to roll back claim to queued, got %s", stateAfterDrop)
		}

		// Call 2 (50ms later): Normal response writer must receive the redelivered message + structured mail_banner on typed replies.
		req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18780/api/v1/tools/exec", strings.NewReader(`{"capability":"collab","operation":"board"}`))
		req2.Header.Set("Authorization", "Bearer "+recvTok)
		req2.Header.Set(workerSessionHeader, "conn_recv_1")
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), msg.Body) || !strings.Contains(rec2.Body.String(), "mail_banner") {
			t.Fatalf("expected redelivered mail + structured mail_banner on Call 2, got code=%d body=%s", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("ReadThen40sPauseWithBoardPollDoesNotDuplicate", func(t *testing.T) {
		st, _ := openCollabTestEnv(t)
		pSend := reliabilityClient(t, st, "claude")
		pRecv := reliabilityClient(t, st, "gemini")
		dSend := Local(st, pSend)
		dRecv := Local(st, pRecv)

		r0 := reliabilityCall(t, dRecv, context.Background(), "jobs", map[string]any{})
		wRecvID := extractHeaderToken(r0.Text, "worker=")
		_ = reliabilityCall(t, dSend, context.Background(), "jobs", map[string]any{})

		noteMsg, _, err := st.SendCollabMessage(pSend, "", engine.CollabSendSpec{
			To:   wRecvID,
			Kind: "note",
			Body: "仅知会：本轮不再改动手机端",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Call 1 at T0 delivers noteMsg.
		r1 := reliabilityCall(t, dRecv, context.Background(), "jobs", map[string]any{})
		if !strings.Contains(r1.Text, noteMsg.ID) {
			t.Fatalf("expected noteMsg delivered on Call 1, got:\n%s", r1.Text)
		}

		// Desktop UI polls board at T+31s and T+40s while agent thinks before Call 2.
		st.RequeueExpiredInflightAt(time.Now().Add(31 * time.Second).UnixMilli())
		st.RequeueExpiredInflightAt(time.Now().Add(40 * time.Second).UnixMilli())

		// Call 2 at T+40s must causally confirm noteMsg and NOT duplicate-deliver it.
		r2 := reliabilityCall(t, dRecv, context.Background(), "jobs", map[string]any{})
		if strings.Contains(r2.Text, noteMsg.Body) {
			t.Fatalf("expected zero duplicate redelivery at T+40s, got:\n%s", r2.Text)
		}
		mAfter2 := reliabilityState(t, st, noteMsg.ID)
		if mAfter2.State != "delivered" || mAfter2.AckRequired || !mAfter2.TransportSeen {
			t.Fatalf("expected causal receipt delivered/ack_required=false/transport_seen=true at T+40s, got %+v", mAfter2)
		}
	})
}

func TestIssue37_BusyDBFailClosedNoFalseRetirementAndRecordedError(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	st.DB.SetMaxOpenConns(1)
	if _, err := st.DB.Exec(`PRAGMA journal_mode=DELETE; PRAGMA busy_timeout=1;`); err != nil {
		t.Fatal(err)
	}

	p := reliabilityClient(t, st, "gemini")
	w1 := st.TouchWorker(p, engine.CollabTouchInput{
		SessionKey: "ws_conn_1",
		Tool:       "jobs",
	})
	if _, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To:   w1.ID,
		Body: "切勿因数据库忙误退工位",
	}); err != nil {
		t.Fatal(err)
	}
	w2Init := st.TouchWorker(p, engine.CollabTouchInput{
		StatelessHTTP: true,
		Tool:          "collab/checkin",
	})

	locker, err := sql.Open("sqlite", filepath.Join(st.Dir, "magterm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	if _, err := locker.Exec(`BEGIN EXCLUSIVE;`); err != nil {
		t.Fatal(err)
	}

	_ = st.TouchWorker(p, engine.CollabTouchInput{
		SessionKey: "ws_conn_1",
		ConvHandle: w2Init.SelfHandle(),
		Tool:       "exec",
	})
	_, _ = locker.Exec(`ROLLBACK;`)

	board, err := st.CollabBoard(engine.Admin, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundW1 := false
	for _, w := range board.Workers {
		if w.ID == w1.ID {
			foundW1 = true
		}
	}
	if !foundW1 {
		t.Fatalf("worker %s with pending unread mail was falsely retired under SQLITE_BUSY", w1.ID)
	}
	var dbDismissed int64
	if err := st.DB.QueryRow(`SELECT dismissed_at FROM collab_workers WHERE id=?`, w1.ID).Scan(&dbDismissed); err != nil || dbDismissed != 0 {
		t.Fatalf("expected db dismissed_at=0, got %d err=%v", dbDismissed, err)
	}
	errs := st.CollabDBErrors()
	hasRetireCheckRecord := false
	for _, e := range errs {
		if strings.HasPrefix(e.Op, "retire_check:"+w1.ID) {
			hasRetireCheckRecord = true
		}
	}
	if !hasRetireCheckRecord {
		t.Fatalf("expected inspectable CollabDBError for retire_check:%s, got %+v", w1.ID, errs)
	}
}
