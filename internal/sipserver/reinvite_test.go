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

// TestReInviteRejected verifies that an in-dialog INVITE is routed by dialog
// ID, not by the Contact user "mcs", and is rejected with 488 (known dialog)
// or 481 (unknown dialog) instead of 404.
func TestReInviteRejected(t *testing.T) {
	const mcsPort = 25104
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

	// Register a fake established A-leg dialog in the registry.
	const callID = "reinvite-test-1"
	dialogID := sip.DialogIDMake(callID, "local-tag", "remote-tag")
	srv.calls.add(&call{
		id: "reinvite-test", aCallID: callID,
		a: &sipgo.DialogServerSession{Dialog: sipgo.Dialog{ID: dialogID}},
	})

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
		Scheme: "sip", User: "1001", Host: "127.0.0.1", Port: 27104,
	}}}

	inv := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", User: "mcs", Host: "127.0.0.1", Port: mcsPort})
	inv.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=remote-tag"))
	inv.AppendHeader(sip.NewHeader("To", "<sip:mcs@mcs.local>;tag=local-tag"))
	inv.AppendHeader(sip.NewHeader("Call-ID", callID))
	inv.AppendHeader(sip.NewHeader("CSeq", "2 INVITE"))
	inv.SetBody(testSDP(29004))
	invCtx, invCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer invCancel()
	dcs, err := dua.WriteInvite(invCtx, inv)
	if err != nil {
		t.Fatalf("write re-invite: %v", err)
	}
	defer dcs.Close()
	err = dcs.WaitAnswer(invCtx, sipgo.AnswerOptions{})
	if err == nil {
		t.Fatalf("re-INVITE unexpectedly answered with %d", dcs.InviteResponse.StatusCode)
	}
	var dialogErr *sipgo.ErrDialogResponse
	if !errors.As(err, &dialogErr) {
		t.Fatalf("re-INVITE error = %v, want a SIP response", err)
	}
	if dialogErr.Res.StatusCode != 488 {
		t.Fatalf("re-INVITE status = %d, want 488", dialogErr.Res.StatusCode)
	}
}
