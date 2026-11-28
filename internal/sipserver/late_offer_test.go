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

func TestLateOfferInvite(t *testing.T) {
	const (
		mcsPort    = 25110
		calleePort = 26110
		callerPort = 27110
		calleeRTP  = 28110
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

	uaB, _ := sipgo.NewUA()
	defer uaB.Close()
	srvB, _ := sipgo.NewServer(uaB)
	duaB := &sipgo.DialogUA{Client: mustClient(t, uaB), ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1002", Host: "127.0.0.1", Port: calleePort,
	}}}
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
	srvB.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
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
		_ = dss.RespondSDP(testSDP(calleeRTP))
	})
	go func() { _ = srvB.ListenAndServe(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", calleePort)) }()
	time.Sleep(200 * time.Millisecond)

	uaA, _ := sipgo.NewUA()
	defer uaA.Close()
	clientA, _ := sipgo.NewClient(uaA)
	duaA := &sipgo.DialogUA{Client: clientA, ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1001", Host: "127.0.0.1", Port: callerPort,
	}}}
	registerForTest(t, clientA, mcsPort, "1001", "pass-1001", fmt.Sprintf("sip:1001@127.0.0.1:%d", callerPort))
	registerForTest(t, clientA, mcsPort, "1002", "pass-1002", fmt.Sprintf("sip:1002@127.0.0.1:%d", calleePort))

	callCtx, callCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer callCancel()
	inv := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	inv.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=late-offer"))
	inv.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	inv.AppendHeader(sip.NewHeader("Call-ID", "late-offer-1"))
	inv.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	dcs, err := duaA.WriteInvite(callCtx, inv)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	defer dcs.Close()
	if err := dcs.WaitAnswer(callCtx, sipgo.AnswerOptions{}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if dcs.InviteResponse.StatusCode != 200 || len(dcs.InviteResponse.Body()) == 0 {
		t.Fatalf("late offer response = %d body=%d", dcs.InviteResponse.StatusCode, len(dcs.InviteResponse.Body()))
	}
	ack := sip.NewRequest(sip.ACK, dcs.InviteResponse.Contact().Address)
	ack.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	ack.SetBody(testSDP(29110))
	if err := dcs.WriteAck(callCtx, ack); err != nil {
		t.Fatalf("write ack answer: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var answered bool
	for time.Now().Before(deadline) {
		for _, v := range srv.ActiveCalls() {
			if v.CallID != "" && v.State == "answered" {
				answered = true
			}
		}
		if answered {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !answered {
		t.Fatalf("late-offer call not answered: %+v", srv.ActiveCalls())
	}
	if err := dcs.Bye(callCtx); err != nil {
		t.Logf("bye: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.ActiveCalls()) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("call still active: %+v", srv.ActiveCalls())
}
