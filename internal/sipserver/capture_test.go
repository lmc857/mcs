package sipserver

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"

	"mcs/internal/config"
	"mcs/internal/store"
)

func TestCaptureManagerWritesPCAP(t *testing.T) {
	cm := newCaptureManager(t.TempDir())
	st, err := cm.Start(5, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Active {
		t.Fatal("capture not active")
	}
	rtp := []byte{0x80, 96, 0, 1, 0, 0, 0, 1, 1, 2, 3, 4, 0xaa, 0xbb}
	cm.Write("192.0.2.10", 4000, "192.0.2.20", 5000, rtp)
	cm.Write("192.0.2.20", 5000, "192.0.2.10", 4000, rtp)
	st = cm.Stop()
	if st.Active || st.Packets != 2 {
		t.Fatalf("status = %+v", st)
	}
	path, err := cm.FilePath(st.Name)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 24 || binary.LittleEndian.Uint32(raw[:4]) != 0xa1b2c3d4 {
		t.Fatalf("bad pcap header len=%d", len(raw))
	}
	off := 24
	count := 0
	for off+16 <= len(raw) {
		n := int(binary.LittleEndian.Uint32(raw[off+8 : off+12]))
		off += 16
		if off+n > len(raw) {
			t.Fatalf("truncated pcap record")
		}
		pkt := raw[off : off+n]
		off += n
		if len(pkt) < 42 {
			t.Fatalf("short ethernet frame")
		}
		if binary.BigEndian.Uint16(pkt[12:14]) != 0x0800 {
			t.Fatalf("not IPv4")
		}
		if pkt[14]>>4 != 4 || pkt[23] != 17 {
			t.Fatalf("bad IPv4/UDP header")
		}
		src := net.IP(pkt[26:30]).String()
		dst := net.IP(pkt[30:34]).String()
		sport := binary.BigEndian.Uint16(pkt[34:36])
		dport := binary.BigEndian.Uint16(pkt[36:38])
		plen := int(binary.BigEndian.Uint16(pkt[38:40])) - 8
		payload := pkt[42 : 42+plen]
		wantSrc, wantDst, wantSport, wantDport := "192.0.2.10", "192.0.2.20", uint16(4000), uint16(5000)
		if count == 1 {
			wantSrc, wantDst, wantSport, wantDport = "192.0.2.20", "192.0.2.10", 5000, 4000
		}
		if src != wantSrc || dst != wantDst || sport != wantSport || dport != wantDport {
			t.Fatalf("frame tuple %s:%d -> %s:%d", src, sport, dst, dport)
		}
		if string(payload) != string(rtp) {
			t.Fatalf("payload mismatch")
		}
		count++
	}
	if count != 2 {
		t.Fatalf("records = %d", count)
	}
}

func TestCaptureManagerRejectsBadName(t *testing.T) {
	cm := newCaptureManager(t.TempDir())
	for _, name := range []string{"../x.pcap", "x.txt", ""} {
		if _, err := cm.FilePath(name); err == nil {
			t.Fatalf("accepted bad name %q", name)
		}
	}
}

func TestRelayCaptureHook(t *testing.T) {
	cm := newCaptureManager(t.TempDir())
	r, err := newRelay()
	if err != nil {
		t.Fatal(err)
	}
	defer r.close()
	s := &Server{capture: cm, advertiseHost: "127.0.0.1"}
	s.attachCapture(r)
	r.setPeer("127.0.0.1", 40000)
	if _, err := cm.Start(5, 10); err != nil {
		t.Fatal(err)
	}
	rtp := []byte{0x80, 96, 0, 1, 0, 0, 0, 1, 1, 2, 3, 4, 0xaa, 0xbb}
	if err := r.send(rtp); err != nil {
		t.Fatal(err)
	}
	st := cm.Stop()
	if st.Packets != 1 {
		t.Fatalf("captured packets = %d", st.Packets)
	}
}

func TestCaptureManagerSIP(t *testing.T) {
	makeRequest := func() *sip.Request {
		req := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: "sip", User: "1002", Host: "192.0.2.20", Port: 5060})
		req.AppendHeader(sip.NewHeader("From", "<sip:1001@192.0.2.10>;tag=a"))
		req.AppendHeader(sip.NewHeader("To", "<sip:1002@192.0.2.20>"))
		req.AppendHeader(sip.NewHeader("Call-ID", "capture-sip"))
		req.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
		req.SetSource("192.0.2.10:5060")
		req.SetDestination("192.0.2.20:5060")
		return req
	}
	for _, network := range []string{"UDP", "TLS"} {
		cm := newCaptureManager(t.TempDir())
		if _, err := cm.Start(5, 10); err != nil {
			t.Fatal(err)
		}
		cm.WriteSIP(makeRequest(), true, network, "192.0.2.10:5060", "192.0.2.20:5060")
		st := cm.Stop()
		if st.Packets != 1 {
			t.Fatalf("%s packets=%d", network, st.Packets)
		}
		path, err := cm.FilePath(st.Name)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) < 24+16+42 {
			t.Fatalf("%s pcap too short", network)
		}
		pkt := raw[24+16:]
		if pkt[23] != 17 && pkt[23] != 6 {
			t.Fatalf("%s proto=%d", network, pkt[23])
		}
		offset := 42
		if pkt[23] == 6 {
			offset = 54
		}
		if !strings.HasPrefix(string(pkt[offset:]), "INVITE ") {
			t.Fatalf("%s SIP payload = %q", network, pkt[offset:offset+min(32, len(pkt)-offset)])
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestCaptureSIPTransportHook(t *testing.T) {
	dir := t.TempDir()
	st := store.New(nil)
	srv, err := New(st, NewAuthenticator("mcs", "test"), store.NewCDRStore(10), store.NewAlarmStore(10), Options{
		Domain: "mcs.local", Advertise: "127.0.0.1:25061", SIPUDP: "127.0.0.1:25061", DataDir: dir,
		Alarm: config.AlarmConfig{Number: "8000"},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, "127.0.0.1:25061") }()
	time.Sleep(150 * time.Millisecond)
	if _, err := srv.StartCapture(5, 10); err != nil {
		t.Fatal(err)
	}

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 25061})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	local := conn.LocalAddr().(*net.UDPAddr)
	msg := "OPTIONS sip:127.0.0.1 SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:" + strconv.Itoa(local.Port) + ";branch=z9hG4bK-capture;rport\r\n" +
		"From: <sip:test@127.0.0.1>;tag=capture\r\n" +
		"To: <sip:127.0.0.1>\r\n" +
		"Call-ID: capture-options\r\n" +
		"CSeq: 1 OPTIONS\r\n" +
		"Contact: <sip:test@127.0.0.1:" + strconv.Itoa(local.Port) + ">\r\n" +
		"Max-Forwards: 70\r\n" +
		"Content-Length: 0\r\n\r\n"
	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("options response: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	stt := srv.StopCapture()
	if stt.Packets < 2 {
		t.Fatalf("captured SIP packets = %d", stt.Packets)
	}
	path, err := srv.CaptureFilePath(stt.Name)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "OPTIONS ") || !strings.Contains(string(raw), "SIP/2.0 200") {
		t.Fatalf("SIP pcap missing request/response")
	}
}
