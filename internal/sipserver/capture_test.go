package sipserver

import (
	"encoding/binary"
	"net"
	"os"
	"testing"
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
