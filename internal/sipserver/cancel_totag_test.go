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

// TestCancelResponsesUseDialogToTag verifies RFC 3261 8.2.6.2 for the CANCEL
// transaction: the 200 to CANCEL, the 180, and the 487 must all carry the same
// UAS To-tag.
func TestCancelResponsesUseDialogToTag(t *testing.T) {
	const (
		mcsPort    = 25111
		calleePort = 26111
		callerPort = 27111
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
	var once sync.Once
	release := make(chan struct{})
	defer close(release)
	srvB.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		dss, err := duaB.ReadInvite(req, tx)
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 400, "Bad Request", nil))
			return
		}
		tx.OnCancel(func(*sip.Request) { once.Do(func() {}) })
		res := sip.NewResponseFromRequest(dss.InviteRequest, 180, "Ringing", nil)
		res.AppendHeader(&duaB.ContactHDR)
		_ = dss.WriteResponse(res)
		<-release
	})
	go func() { _ = srvB.ListenAndServe(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", calleePort)) }()
	time.Sleep(200 * time.Millisecond)

	uaA, _ := sipgo.NewUA()
	defer uaA.Close()
	clientA, _ := sipgo.NewClient(uaA)
	registerForTest(t, clientA, mcsPort, "1001", "pass-1001", fmt.Sprintf("sip:1001@127.0.0.1:%d", callerPort))
	registerForTest(t, clientA, mcsPort, "1002", "pass-1002", fmt.Sprintf("sip:1002@127.0.0.1:%d", calleePort))

	inv := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort, User: "1002"})
	inv.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=to-tag-test"))
	inv.AppendHeader(sip.NewHeader("To", "<sip:1002@mcs.local>"))
	inv.AppendHeader(sip.NewHeader("Call-ID", "cancel-totag-1"))
	inv.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	inv.AppendHeader(sip.NewHeader("Contact", fmt.Sprintf("<sip:1001@127.0.0.1:%d>", callerPort)))
	inv.SetBody(testSDP(29111))
	invCtx, invCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer invCancel()
	tx, err := clientA.TransactionRequest(invCtx, inv)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Terminate()
	responses := make(chan *sip.Response, 16)
	go func() {
		for res := range tx.Responses() {
			select {
			case responses <- res:
			default:
			}
		}
	}()

	var tag180 string
	deadline := time.After(3 * time.Second)
	for tag180 == "" {
		select {
		case res := <-responses:
			if res.StatusCode == 180 {
				tag180, _ = res.To().Params.Get("tag")
			}
		case <-deadline:
			t.Fatalf("no 180 from MCS")
		}
	}

	cancelReq := sip.NewRequest(sip.CANCEL, inv.Recipient)
	cancelReq.AppendHeader(sip.HeaderClone(inv.Via()))
	cancelReq.AppendHeader(sip.HeaderClone(inv.From()))
	cancelReq.AppendHeader(sip.HeaderClone(inv.To()))
	cancelReq.AppendHeader(sip.HeaderClone(inv.CallID()))
	cancelReq.AppendHeader(&sip.CSeqHeader{SeqNo: inv.CSeq().SeqNo, MethodName: sip.CANCEL})
	cancelReq.SetSource(inv.Source())
	cancelReq.Laddr = inv.Laddr
	cancelRes, err := clientA.Do(invCtx, cancelReq)
	if err != nil {
		t.Fatalf("CANCEL: %v", err)
	}
	if cancelRes.StatusCode != 200 {
		t.Fatalf("CANCEL status = %d", cancelRes.StatusCode)
	}
	tag200, _ := cancelRes.To().Params.Get("tag")

	var tag487 string
	deadline = time.After(3 * time.Second)
	for tag487 == "" {
		select {
		case res := <-responses:
			if res.StatusCode == 487 {
				tag487, _ = res.To().Params.Get("tag")
			}
		case <-deadline:
			t.Fatalf("no 487 from MCS")
		}
	}
	if tag180 == "" || tag200 != tag180 || tag487 != tag180 {
		t.Fatalf("To-tags differ: 180=%q CANCEL200=%q 487=%q", tag180, tag200, tag487)
	}
}
