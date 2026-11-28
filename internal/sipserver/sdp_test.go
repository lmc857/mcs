package sipserver

import (
	"strings"
	"testing"
)

func TestRewriteSDPWithVideo(t *testing.T) {
	body := []byte("v=0\r\no=- 1 1 IN IP4 10.0.0.5\r\ns=-\r\nc=IN IP4 10.0.0.5\r\nt=0 0\r\n" +
		"m=audio 10000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n" +
		"m=video 10002 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=fmtp:96 packetization-mode=1\r\n")
	out, err := rewriteSDP(body, 20000, 20002, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	info := parseSDP(out)
	if info.AudioPort != 20000 || info.VideoPort != 20002 {
		t.Fatalf("ports audio=%d video=%d", info.AudioPort, info.VideoPort)
	}
	if info.ConnIP != "192.0.2.10" {
		t.Fatalf("conn = %s", info.ConnIP)
	}
	if !info.HasVideo || info.VideoCodec != "H264" {
		t.Fatalf("video = %+v", info)
	}
}

func TestRewriteSDPDisablesVideo(t *testing.T) {
	body := []byte("v=0\r\no=- 1 1 IN IP4 10.0.0.5\r\ns=-\r\nc=IN IP4 10.0.0.5\r\nt=0 0\r\n" +
		"m=audio 10000 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n" +
		"m=video 10002 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\n")
	out, err := rewriteSDP(body, 20000, 0, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	info := parseSDP(out)
	if info.AudioPort != 20000 || info.VideoPort != 0 {
		t.Fatalf("ports audio=%d video=%d", info.AudioPort, info.VideoPort)
	}
}

func TestRewriteSDPPreservesDisabledAudio(t *testing.T) {
	body := []byte("v=0\r\no=- 1 1 IN IP4 10.0.0.5\r\ns=-\r\nc=IN IP4 10.0.0.5\r\nt=0 0\r\n" +
		"m=audio 0 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=rtcp:4019 IN IP4 10.0.0.5\r\na=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:old\r\n")
	out, err := rewriteSDPWithCrypto(body, 20000, 20001, 0, 0, "192.0.2.10",
		"1 AES_CM_128_HMAC_SHA1_80 inline:key", "")
	if err != nil {
		t.Fatal(err)
	}
	info := parseSDP(out)
	if info.AudioPort != 0 {
		t.Fatalf("disabled audio port = %d, want 0\n%s", info.AudioPort, out)
	}
	if strings.Contains(string(out), "a=rtcp:") || strings.Contains(string(out), "a=crypto:") {
		t.Fatalf("disabled audio got RTCP/crypto attributes:\n%s", out)
	}
}

func TestParseSDPMediaLevelConnIPAndIPv6(t *testing.T) {
	body := []byte("v=0\r\no=- 1 1 IN IP4 10.0.0.1\r\ns=-\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\n" +
		"m=audio 4000 RTP/AVP 0\r\nc=IN IP4 10.0.0.2\r\n" +
		"m=video 5000 RTP/AVP 96\r\nc=IN IP6 2001:db8::1\r\n")
	info := parseSDP(body)
	if info.AudioConnIP != "10.0.0.2" {
		t.Fatalf("audio c= = %q", info.AudioConnIP)
	}
	if !info.HasIPv6 {
		t.Fatal("IPv6 c= not detected")
	}
	if info.AudioLines != 1 || info.VideoLines != 1 {
		t.Fatalf("media lines = audio %d video %d", info.AudioLines, info.VideoLines)
	}
	body = []byte("v=0\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\n" +
		"m=audio 4000 RTP/AVP 0\r\nm=audio 4002 RTP/AVP 8\r\n")
	info = parseSDP(body)
	if info.AudioLines != 2 {
		t.Fatalf("audio lines = %d, want 2", info.AudioLines)
	}
}

func TestParseSDPRejectsAmbiguousPayloadType(t *testing.T) {
	info := parseSDP([]byte("v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 4000 RTP/AVP 64\r\n"))
	if !info.BadPayloadType {
		t.Fatal("PT 64 not flagged as ambiguous for RTCP demux")
	}
	info = parseSDP([]byte("v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 4000 RTP/AVP 96\r\n"))
	if info.BadPayloadType {
		t.Fatal("PT 96 wrongly flagged")
	}
}
