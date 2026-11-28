package sipserver

import (
	"context"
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

// TestCancelDuringRingingCancelsBLeg verifies RFC 3261 9.2: a caller CANCEL
// while the INVITE is ringing must cancel the B-leg and leave no active call.
func TestCancelDuringRingingCancelsBLeg(t *testing.T) {
	const (
		mcsPort    = 25101
		calleePort = 26101
		callerPort = 27101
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

	// Callee stays in the early dialog until the test releases it.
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
	calleeCanceled := make(chan struct{})
	var cancelOnce sync.Once
	release := make(chan struct{})
	defer close(release)
	srvB.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		dss, err := duaB.ReadInvite(req, tx)
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 400, "Bad Request", nil))
			return
		}
		tx.OnCancel(func(*sip.Request) { cancelOnce.Do(func() { close(calleeCanceled) }) })
		res := sip.NewResponseFromRequest(dss.InviteRequest, 180, "Ringing", nil)
		res.AppendHeader(&duaB.ContactHDR)
		_ = dss.WriteResponse(res)
		<-release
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

	inviteCtx, inviteCancel := context.WithCancel(context.Background())
	defer inviteCancel()
	inv := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	inv.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=cancel-test"))
	inv.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	inv.AppendHeader(sip.NewHeader("Call-ID", "cancel-test-1"))
	inv.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	inv.SetBody(testSDP(29001))
	dcs, err := duaA.WriteInvite(inviteCtx, inv)
	if err != nil {
		t.Fatalf("write invite: %v", err)
	}
	defer dcs.Close()

	got180 := make(chan struct{})
	got180Tag := make(chan string, 1)
	var got180Once sync.Once
	answerErr := make(chan error, 1)
	go func() {
		answerErr <- dcs.WaitAnswer(inviteCtx, sipgo.AnswerOptions{OnResponse: func(res *sip.Response) error {
			if res.StatusCode == 180 {
				got180Once.Do(func() {
					tag, _ := res.To().Params.Get("tag")
					got180Tag <- tag
					close(got180)
				})
			}
			return nil
		}})
	}()
	select {
	case <-got180:
	case <-time.After(3 * time.Second):
		t.Fatal("no 180 from MCS")
	}
	tag180 := <-got180Tag

	// Caller hangs up while ringing.
	inviteCancel()
	select {
	case <-answerErr:
	case <-time.After(3 * time.Second):
		t.Fatal("caller WaitAnswer did not return after CANCEL")
	}
	if dcs.InviteResponse == nil || dcs.InviteResponse.StatusCode != 487 {
		t.Fatalf("caller final response = %v, want 487", dcs.InviteResponse)
	}
	if tag, _ := dcs.InviteResponse.To().Params.Get("tag"); tag != tag180 {
		t.Fatalf("487 To-tag = %q, 180 To-tag = %q; RFC 3261 8.2.6.2 violated", tag, tag180)
	}
	select {
	case <-calleeCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("B-leg did not receive CANCEL")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.ActiveCalls()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("call still active after caller CANCEL: %+v", srv.ActiveCalls())
}
