package sipserver

import (
	"context"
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

// TestByeWithWrongDialogTagRejected verifies RFC 3261 12.2.2: a BYE must be
// matched by Call-ID plus both dialog tags, not by Call-ID alone.
func TestByeWithWrongDialogTagRejected(t *testing.T) {
	const mcsPort = 25105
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

	const callID = "bye-spoof-1"
	srv.calls.add(&call{
		id: "bye-spoof", aCallID: callID,
		a: &sipgo.DialogServerSession{Dialog: sipgo.Dialog{
			ID: sip.DialogIDMake(callID, "local-tag", "remote-tag"),
		}},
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
	bye := sip.NewRequest(sip.BYE, sip.Uri{Scheme: "sip", User: "mcs", Host: "127.0.0.1", Port: mcsPort})
	bye.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=remote-tag"))
	bye.AppendHeader(sip.NewHeader("To", "<sip:mcs@mcs.local>;tag=wrong-local-tag"))
	bye.AppendHeader(sip.NewHeader("Call-ID", callID))
	bye.AppendHeader(sip.NewHeader("CSeq", "2 BYE"))
	reqCtx, reqCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer reqCancel()
	res, err := client.Do(reqCtx, bye)
	if err != nil {
		t.Fatalf("bye: %v", err)
	}
	if res.StatusCode != 481 {
		t.Fatalf("BYE with wrong tag status = %d, want 481", res.StatusCode)
	}
	if len(srv.ActiveCalls()) != 1 {
		t.Fatalf("spoofed BYE removed the fake dialog: %+v", srv.ActiveCalls())
	}
}
