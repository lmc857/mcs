package sipserver

import (
	"encoding/binary"
	"testing"
)

func TestResampleAndULawFrames(t *testing.T) {
	const srcRate = 24000
	const seconds = 0.1
	samples := int(srcRate * seconds)
	dataSize := samples * 2
	wav := make([]byte, 44+dataSize)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(36+dataSize))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], srcRate)
	binary.LittleEndian.PutUint32(wav[28:32], srcRate*2)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], uint32(dataSize))

	pcm, rate, err := parseWAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	if rate != srcRate {
		t.Fatalf("rate = %d", rate)
	}
	frames := ulawFrames(pcm, rate)
	if len(frames) != 5 {
		t.Fatalf("frames = %d, want 5", len(frames))
	}
	for _, f := range frames {
		if len(f) != 160 {
			t.Fatalf("frame len = %d", len(f))
		}
	}
}

func TestTranscodeG711RTP(t *testing.T) {
	pkt := make([]byte, 12+160)
	pkt[0] = 0x80
	pkt[1] = 0
	for i := 12; i < len(pkt); i++ {
		pkt[i] = 0xFF
	}
	alaw := transcodeRTP(pkt, "PCMU", "PCMA")
	if alaw[1]&0x7f != 8 {
		t.Fatalf("PCMA pt = %d", alaw[1]&0x7f)
	}
	ulaw := transcodeRTP(alaw, "PCMA", "PCMU")
	if ulaw[1]&0x7f != 0 {
		t.Fatalf("PCMU pt = %d", ulaw[1]&0x7f)
	}
	if len(ulaw) != len(pkt) {
		t.Fatalf("len = %d", len(ulaw))
	}
}

func TestALawRoundTrip(t *testing.T) {
	samples := []int16{-30000, -1000, -1, 0, 1, 1000, 30000}
	enc := encodeALaw(samples)
	for i, b := range enc {
		got := decodeALaw(b)
		want := samples[i]
		diff := int(got) - int(want)
		if diff < 0 {
			diff = -diff
		}
		if diff > 256 {
			t.Fatalf("sample %d: got %d want %d", i, got, want)
		}
	}
}

func TestTranscodePreservesEventsAndHeaders(t *testing.T) {
	// telephone-event must never be treated as G.711 samples.
	event := make([]byte, 16)
	event[0] = 0x80
	event[1] = 101
	event[12] = 0x0a
	event[13] = 0x00
	event[14] = 0x00
	event[15] = 0x50
	out := transcodeRTP(event, "PCMU", "PCMA")
	if len(out) != len(event) {
		t.Fatalf("event len = %d, want %d", len(out), len(event))
	}
	for i := range event {
		if out[i] != event[i] {
			t.Fatalf("telephone-event mutated at %d: %x", i, out)
		}
	}

	// CSRC list and header extension must be kept intact and skipped when
	// converting the payload.
	pkt := make([]byte, 16+4+160)
	pkt[0] = 0x91 // V=2, CC=1, X=1
	pkt[1] = 0
	pkt[2], pkt[3] = 0, 1
	pkt[4], pkt[7] = 0, 1
	for i := 12; i < 16; i++ {
		pkt[i] = 0xAA // CSRC
	}
	// extension: profile 0xBEDE, length 1 (4 bytes)
	pkt[16], pkt[17] = 0xBE, 0xDE
	pkt[18], pkt[19] = 0, 1
	for i := 20; i < len(pkt); i++ {
		pkt[i] = 0xFF
	}
	out = transcodeRTP(pkt, "PCMU", "PCMA")
	if len(out) != len(pkt) {
		t.Fatalf("len = %d, want %d", len(out), len(pkt))
	}
	if out[0] != pkt[0] || out[1]&0x7f != 8 {
		t.Fatalf("header not preserved: %x", out[:2])
	}
	for i := 2; i < 20; i++ {
		if out[i] != pkt[i] {
			t.Fatalf("header byte %d changed: %x -> %x", i, pkt[i], out[i])
		}
	}
}
