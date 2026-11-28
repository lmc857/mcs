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

func TestInfoDialogValidation(t *testing.T) {
	const mcsPort = 25108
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

	const callID = "info-dialog-1"
	srv.calls.add(&call{
		id: "info-dialog", aCallID: callID,
		a: &sipgo.DialogServerSession{Dialog: sipgo.Dialog{
			ID: sip.DialogIDMake(callID, "local-tag", "remote-tag"),
		}},
	})

	ua, _ := sipgo.NewUA()
	defer ua.Close()
	client, _ := sipgo.NewClient(ua)
	recipient := sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort}

	build := func(ct string) *sip.Request {
		req := sip.NewRequest(sip.INFO, recipient)
		req.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=remote-tag"))
		req.AppendHeader(sip.NewHeader("To", "<sip:mcs@mcs.local>;tag=local-tag"))
		req.AppendHeader(sip.NewHeader("Call-ID", callID))
		req.AppendHeader(sip.NewHeader("CSeq", "2 INFO"))
		if ct != "" {
			req.AppendHeader(sip.NewHeader("Content-Type", ct))
			req.SetBody([]byte("Signal=1\r\nDuration=200\r\n"))
		}
		return req
	}

	res, err := client.Do(context.Background(), build("application/dtmf-relay"))
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("supported INFO status = %d", res.StatusCode)
	}
	res, err = client.Do(context.Background(), build("application/json"))
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 415 {
		t.Fatalf("unsupported INFO status = %d, want 415", res.StatusCode)
	}
	unknown := sip.NewRequest(sip.INFO, recipient)
	unknown.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=unknown"))
	unknown.AppendHeader(sip.NewHeader("To", "<sip:mcs@mcs.local>;tag=unknown-local"))
	unknown.AppendHeader(sip.NewHeader("Call-ID", "no-such-dialog"))
	unknown.AppendHeader(sip.NewHeader("CSeq", "2 INFO"))
	res, err = client.Do(context.Background(), unknown)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 481 {
		t.Fatalf("unknown-dialog INFO status = %d, want 481", res.StatusCode)
	}
}

func TestInviteOfflineTargetUses480(t *testing.T) {
	const mcsPort = 25109
	st := store.New([]config.DeviceConfig{{Ext: "1002", Name: "offline phone", Password: "pass-1002"}})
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

	ua, _ := sipgo.NewUA()
	defer ua.Close()
	client, _ := sipgo.NewClient(ua)
	dua := &sipgo.DialogUA{Client: client, ContactHDR: sip.ContactHeader{Address: sip.Uri{
		Scheme: "sip", User: "1001", Host: "127.0.0.1", Port: 27109,
	}}}
	invite := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	invite.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=offline-test"))
	invite.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	invite.AppendHeader(sip.NewHeader("Call-ID", "offline-1"))
	invite.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	invite.SetBody(testSDP(29109))
	invCtx, invCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer invCancel()
	dcs, err := dua.WriteInvite(invCtx, invite)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	defer dcs.Close()
	err = dcs.WaitAnswer(invCtx, sipgo.AnswerOptions{})
	if err == nil {
		t.Fatalf("offline target unexpectedly answered %d", dcs.InviteResponse.StatusCode)
	}
	var de *sipgo.ErrDialogResponse
	if !errors.As(err, &de) || de.Res.StatusCode != 480 {
		t.Fatalf("offline target response = %v, want 480", err)
	}
}
