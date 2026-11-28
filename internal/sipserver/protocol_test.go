package sipserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"mcs/internal/config"
	"mcs/internal/store"
)

func TestMethodAndRequireCompliance(t *testing.T) {
	const mcsPort = 25107
	srv, err := New(store.New(nil), NewAuthenticator("mcs", "test-secret"),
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

	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	client, err := sipgo.NewClient(ua)
	if err != nil {
		t.Fatal(err)
	}
	dua := &sipgo.DialogUA{Client: client, ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1001", Host: "127.0.0.1", Port: 27107,
	}}}
	recipient := sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort}

	opts := sip.NewRequest(sip.OPTIONS, recipient)
	optsRes, err := client.Do(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if optsRes.StatusCode != 200 {
		t.Fatalf("OPTIONS status = %d", optsRes.StatusCode)
	}
	if allow := optsRes.GetHeader("Allow"); allow == nil || allow.Value() == "" {
		t.Fatal("OPTIONS 200 has no Allow")
	}

	msg := sip.NewRequest(sip.MESSAGE, recipient)
	msg.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=msg"))
	msg.AppendHeader(sip.NewHeader("To", "<sip:1001@mcs.local>"))
	msg.AppendHeader(sip.NewHeader("Call-ID", "method-1"))
	msg.AppendHeader(sip.NewHeader("CSeq", "1 MESSAGE"))
	msgRes, err := client.Do(context.Background(), msg)
	if err != nil {
		t.Fatal(err)
	}
	if msgRes.StatusCode != 405 {
		t.Fatalf("MESSAGE status = %d, want 405", msgRes.StatusCode)
	}
	if allow := msgRes.GetHeader("Allow"); allow == nil || allow.Value() == "" {
		t.Fatal("405 has no Allow")
	}

	invite := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	invite.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=req-test"))
	invite.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	invite.AppendHeader(sip.NewHeader("Call-ID", "require-1"))
	invite.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	invite.AppendHeader(sip.NewHeader("Require", "100rel"))
	invite.SetBody(testSDP(29107))
	invCtx, invCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer invCancel()
	dcs, err := dua.WriteInvite(invCtx, invite)
	if err != nil {
		t.Fatalf("write invite: %v", err)
	}
	defer dcs.Close()
	err = dcs.WaitAnswer(invCtx, sipgo.AnswerOptions{})
	var dialogErr *sipgo.ErrDialogResponse
	if !errors.As(err, &dialogErr) || dialogErr.Res.StatusCode != 420 {
		t.Fatalf("Require:100rel -> %v, want 420", err)
	}
	if h := dialogErr.Res.GetHeader("Unsupported"); h == nil || h.Value() == "" {
		t.Fatal("420 has no Unsupported")
	}

	badBody := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	badBody.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=body-test"))
	badBody.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	badBody.AppendHeader(sip.NewHeader("Call-ID", "body-1"))
	badBody.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	badBody.AppendHeader(sip.NewHeader("Content-Type", "application/json"))
	badBody.SetBody([]byte(`{"x":1}`))
	dcs2, err := dua.WriteInvite(invCtx, badBody)
	if err != nil {
		t.Fatalf("write bad-body invite: %v", err)
	}
	defer dcs2.Close()
	err = dcs2.WaitAnswer(invCtx, sipgo.AnswerOptions{})
	if !errors.As(err, &dialogErr) || dialogErr.Res.StatusCode != 415 {
		t.Fatalf("non-SDP body -> %v, want 415", err)
	}
	if h := dialogErr.Res.GetHeader("Accept"); h == nil || h.Value() == "" {
		t.Fatal("415 has no Accept")
	}
}
