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

// TestCalleeByeEndsCall verifies that a BYE from the B-leg matches the UAC
// dialog ID (MCS is UAC on the B-leg) and tears down the A-leg.
func TestCalleeByeEndsCall(t *testing.T) {
	const (
		mcsPort    = 25106
		calleePort = 26106
		callerPort = 27106
		calleeRTP  = 28106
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

	// Callee answers and then sends BYE.
	uaB, _ := sipgo.NewUA()
	defer uaB.Close()
	srvB, _ := sipgo.NewServer(uaB)
	duaB := &sipgo.DialogUA{Client: mustClient(t, uaB), ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1002", Host: "127.0.0.1", Port: calleePort,
	}}}
	calleeByeSent := make(chan struct{})
	var (
		calleeMu sync.Mutex
		calleeDS *sipgo.DialogServerSession
	)
	srvB.OnAck(func(req *sip.Request, tx sip.ServerTransaction) {
		calleeMu.Lock()
		dss := calleeDS
		calleeMu.Unlock()
		if dss != nil {
			_ = dss.ReadAck(req, tx)
		}
	})
	srvB.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		dss, err := duaB.ReadInvite(req, tx)
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 400, "Bad Request", nil))
			return
		}
		calleeMu.Lock()
		calleeDS = dss
		calleeMu.Unlock()
		if err := dss.RespondSDP(testSDP(calleeRTP)); err != nil {
			t.Logf("callee answer: %v", err)
			return
		}
		byeCtx, byeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = dss.Bye(byeCtx)
		byeCancel()
		close(calleeByeSent)
	})
	go func() { _ = srvB.ListenAndServe(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", calleePort)) }()
	time.Sleep(200 * time.Millisecond)

	uaA, _ := sipgo.NewUA()
	defer uaA.Close()
	srvA, _ := sipgo.NewServer(uaA)
	callerBye := make(chan struct{})
	srvA.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		select {
		case <-callerBye:
		default:
			close(callerBye)
		}
	})
	clientA, _ := sipgo.NewClient(uaA)
	duaA := &sipgo.DialogUA{Client: clientA, ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1001", Host: "127.0.0.1", Port: callerPort,
	}}}
	go func() { _ = srvA.ListenAndServe(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", callerPort)) }()
	time.Sleep(200 * time.Millisecond)
	registerForTest(t, clientA, mcsPort, "1001", "pass-1001", fmt.Sprintf("sip:1001@127.0.0.1:%d", callerPort))
	registerForTest(t, clientA, mcsPort, "1002", "pass-1002", fmt.Sprintf("sip:1002@127.0.0.1:%d", calleePort))

	callCtx, callCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer callCancel()
	inv := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	inv.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=callee-bye-test"))
	inv.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	inv.AppendHeader(sip.NewHeader("Call-ID", "callee-bye-1"))
	inv.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	inv.SetBody(testSDP(29106))
	dcs, err := duaA.WriteInvite(callCtx, inv)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	defer dcs.Close()
	if err := dcs.WaitAnswer(callCtx, sipgo.AnswerOptions{}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if err := dcs.Ack(callCtx); err != nil {
		t.Fatalf("ack: %v", err)
	}
	select {
	case <-calleeByeSent:
	case <-time.After(3 * time.Second):
		t.Fatal("callee BYE was not accepted")
	}
	select {
	case <-callerBye:
	case <-time.After(3 * time.Second):
		t.Fatal("MCS did not BYE the caller after callee BYE")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.ActiveCalls()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("call still active after callee BYE: %+v", srv.ActiveCalls())
}
