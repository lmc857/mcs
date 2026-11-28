package sipserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"mcs/internal/config"
	"mcs/internal/store"
)

// TestBleg200InvalidSDPRejected verifies RFC 3261 13.2.2.4 and RFC 3264:
// when the callee answers 200 but MCS cannot use the answer, MCS must ACK and
// BYE the callee, and must not forward a body-less 200 OK to the caller.
func TestBleg200InvalidSDPRejected(t *testing.T) {
	const (
		mcsPort    = 25102
		calleePort = 26102
		callerPort = 27102
	)
	st := store.New([]config.DeviceConfig{
		{Ext: "1001", Name: "caller", Password: "pass-1001"},
		{Ext: "1002", Name: "callee", Password: "pass-1002"},
	})
	srv, err := New(st, NewAuthenticator("mcs", "test-secret"),
		store.NewCDRStore(10), store.NewAlarmStore(10), Options{
			Domain: "mcs.local", Advertise: fmt.Sprintf("127.0.0.1:%d", mcsPort),
			DataDir: t.TempDir(), Alarm: config.AlarmConfig{Number: "8000"},
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, fmt.Sprintf("127.0.0.1:%d", mcsPort)) }()
	defer srv.Close()
	time.Sleep(200 * time.Millisecond)

	uaB, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer uaB.Close()
	srvB, err := sipgo.NewServer(uaB)
	if err != nil {
		t.Fatal(err)
	}
	duaB := &sipgo.DialogUA{Client: mustClient(t, uaB), ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1002", Host: "127.0.0.1", Port: calleePort,
	}}}
	calleeBye := make(chan struct{})
	var byeOnce sync.Once
	srvB.OnAck(func(*sip.Request, sip.ServerTransaction) {})
	srvB.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		byeOnce.Do(func() { close(calleeBye) })
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	})
	srvB.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		dss, err := duaB.ReadInvite(req, tx)
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 400, "Bad Request", nil))
			return
		}
		// Deliberately answer 200 without an SDP answer. MCS must ACK this
		// 2xx and terminate the confirmed dialog with BYE.
		_ = dss.Respond(200, "OK", nil)
	})
	go func() { _ = srvB.ListenAndServe(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", calleePort)) }()
	time.Sleep(200 * time.Millisecond)

	uaA, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer uaA.Close()
	clientA, err := sipgo.NewClient(uaA)
	if err != nil {
		t.Fatal(err)
	}
	duaA := &sipgo.DialogUA{Client: clientA, ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1001", Host: "127.0.0.1", Port: callerPort,
	}}}
	registerForTest(t, clientA, mcsPort, "1001", "pass-1001", fmt.Sprintf("sip:1001@127.0.0.1:%d", callerPort))
	registerForTest(t, clientA, mcsPort, "1002", "pass-1002", fmt.Sprintf("sip:1002@127.0.0.1:%d", calleePort))

	inviteCtx, inviteCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer inviteCancel()
	inv := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	inv.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=bleg200-test"))
	inv.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	inv.AppendHeader(sip.NewHeader("Call-ID", "bleg200-test-1"))
	inv.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	inv.SetBody(testSDP(29002))
	dcs, err := duaA.WriteInvite(inviteCtx, inv)
	if err != nil {
		t.Fatalf("write invite: %v", err)
	}
	defer dcs.Close()
	err = dcs.WaitAnswer(inviteCtx, sipgo.AnswerOptions{})
	if err == nil {
		t.Fatalf("caller got 200 with body=%d bytes; expected a 4xx/5xx after the invalid B-leg answer", len(dcs.InviteResponse.Body()))
	}
	var dialogErr *sipgo.ErrDialogResponse
	if errors.As(err, &dialogErr) {
		if dialogErr.Res.StatusCode == 200 {
			t.Fatalf("caller got 200 OK with no usable SDP answer")
		}
		t.Logf("caller rejected with %d %s", dialogErr.Res.StatusCode, dialogErr.Res.Reason)
	} else {
		t.Logf("caller got error (acceptable): %v", err)
	}

	select {
	case <-calleeBye:
	case <-time.After(3 * time.Second):
		t.Fatal("B-leg did not receive BYE after MCS rejected its 2xx answer")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.ActiveCalls()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("call still active after invalid B-leg 200: %+v", srv.ActiveCalls())
}
