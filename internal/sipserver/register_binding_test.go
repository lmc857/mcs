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

func testRegisterRequest(mcsPort int, contact, expires, callID string) *sip.Request {
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: mcsPort})
	req.AppendHeader(sip.NewHeader("From", "<sip:1001@mcs.local>;tag=reg-"+callID))
	req.AppendHeader(sip.NewHeader("To", "<sip:1001@mcs.local>"))
	req.AppendHeader(sip.NewHeader("Call-ID", callID))
	req.AppendHeader(sip.NewHeader("CSeq", "1 REGISTER"))
	if contact != "" {
		req.AppendHeader(sip.NewHeader("Contact", contact))
	}
	if expires != "" {
		req.AppendHeader(sip.NewHeader("Expires", expires))
	}
	return req
}

func doTestRegister(t *testing.T, client *sipgo.Client, mcsPort int, contact, expires, callID string) *sip.Response {
	t.Helper()
	req := testRegisterRequest(mcsPort, contact, expires, callID)
	res, err := client.Do(context.Background(), req)
	if err != nil {
		t.Fatalf("register %s: %v", callID, err)
	}
	if res.StatusCode == 401 {
		res, err = client.DoDigestAuth(context.Background(), req, res, sipgo.DigestAuth{Username: "1001", Password: "pass-1001"})
		if err != nil {
			t.Fatalf("digest register %s: %v", callID, err)
		}
	}
	return res
}

func TestRegisterBindingSemantics(t *testing.T) {
	const mcsPort = 25103
	st := store.New([]config.DeviceConfig{{Ext: "1001", Password: "pass-1001"}})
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

	ua, err := sipgo.NewUA()
	if err != nil {
		t.Fatal(err)
	}
	defer ua.Close()
	client, err := sipgo.NewClient(ua)
	if err != nil {
		t.Fatal(err)
	}

	res := doTestRegister(t, client, mcsPort, "<sip:1001@127.0.0.1:5099>", "60", "binding-reg-1")
	if res.StatusCode != 200 {
		t.Fatalf("register status = %d", res.StatusCode)
	}
	ch := res.Contact()
	if ch == nil {
		t.Fatal("200 OK has no Contact binding")
	}
	if got, _ := paramValueCI(ch.Params, "expires"); got != "60" {
		t.Fatalf("response Contact expires = %q, want 60", got)
	}

	// RFC 3261 10.2.3: a REGISTER without Contact returns the bindings.
	query := doTestRegister(t, client, mcsPort, "", "", "binding-query-1")
	if query.StatusCode != 200 {
		t.Fatalf("query status = %d", query.StatusCode)
	}
	qc := query.Contact()
	if qc == nil {
		t.Fatal("REGISTER query 200 OK has no current binding")
	}
	if got, _ := paramValueCI(qc.Params, "expires"); got == "" {
		t.Fatal("query response Contact has no expires parameter")
	}

	// RFC 3261 10.3 step 7: Contact expires wins over the Expires header.
	res = doTestRegister(t, client, mcsPort, "<sip:1001@127.0.0.1:5099>;expires=20", "300", "binding-reg-2")
	if res.StatusCode != 200 {
		t.Fatalf("precedence register status = %d", res.StatusCode)
	}
	ch = res.Contact()
	if ch == nil {
		t.Fatal("precedence 200 OK has no Contact")
	}
	if got, _ := paramValueCI(ch.Params, "expires"); got != "20" {
		t.Fatalf("response Contact expires = %q, want 20 (Contact param precedence)", got)
	}

	// Invalid Expires must be rejected, not treated as zero/unregister.
	res = doTestRegister(t, client, mcsPort, "<sip:1001@127.0.0.1:5099>", "abc", "binding-bad-expires")
	if res.StatusCode != 400 {
		t.Fatalf("invalid Expires status = %d, want 400", res.StatusCode)
	}

	// Contact:* is only valid with Expires: 0.
	res = doTestRegister(t, client, mcsPort, "*", "", "binding-star-no-expires")
	if res.StatusCode != 400 {
		t.Fatalf("Contact:* without Expires status = %d, want 400", res.StatusCode)
	}
	if _, _, ok := st.Binding("1001"); !ok {
		t.Fatal("binding disappeared after invalid Contact:*")
	}
	res = doTestRegister(t, client, mcsPort, "*", "0", "binding-star-unregister")
	if res.StatusCode != 200 {
		t.Fatalf("Contact:* with Expires:0 status = %d, want 200", res.StatusCode)
	}
	if _, _, ok := st.Binding("1001"); ok {
		t.Fatal("binding still present after Contact:* with Expires:0")
	}
}
