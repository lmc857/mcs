package sipserver

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
)

const (
	captureDefaultDurationS = 60
	captureMaxDurationS     = 600
	captureDefaultMaxMB     = 100
	captureMaxMaxMB         = 500
	captureSnaplen          = 65535
)

// CaptureStatus is the JSON view of the current media capture.
type CaptureStatus struct {
	Active    bool   `json:"active"`
	Name      string `json:"name,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	DurationS int    `json:"duration_s,omitempty"`
	Packets   uint64 `json:"packets"`
	Bytes     int64  `json:"bytes"`
	Error     string `json:"error,omitempty"`
}

// CaptureFile describes a completed or active pcap file.
type CaptureFile struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	StartedAt string `json:"started_at,omitempty"`
	Active    bool   `json:"active"`
}

type captureManager struct {
	mu        sync.Mutex
	dataDir   string
	dir       string
	file      *os.File
	name      string
	started   time.Time
	deadline  time.Time
	duration  int
	maxBytes  int64
	written   int64
	packets   uint64
	packetID  uint16
	active    bool
	lastError string
	timer     *time.Timer
	tcpFlows  map[string]uint32
}

func newCaptureManager(dataDir string) *captureManager {
	return &captureManager{
		dataDir:  dataDir,
		dir:      filepath.Join(dataDir, "captures"),
		tcpFlows: map[string]uint32{},
	}
}

// StartCapture starts a packet capture. It does not use libpcap or root
// privileges; RTP/RTCP relayed by MCS and SIP messages handled by MCS are
// captured.
func (s *Server) StartCapture(durationS, maxMB int) (CaptureStatus, error) {
	if s.capture == nil {
		return CaptureStatus{}, errors.New("capture unavailable")
	}
	return s.capture.Start(durationS, maxMB)
}

func (s *Server) StopCapture() CaptureStatus {
	if s.capture == nil {
		return CaptureStatus{}
	}
	return s.capture.Stop()
}

func (s *Server) CaptureStatus() CaptureStatus {
	if s.capture == nil {
		return CaptureStatus{}
	}
	return s.capture.Status()
}

func (s *Server) CaptureFiles() []CaptureFile {
	if s.capture == nil {
		return nil
	}
	return s.capture.Files()
}

func (s *Server) CaptureFilePath(name string) (string, error) {
	if s.capture == nil {
		return "", errors.New("capture unavailable")
	}
	return s.capture.FilePath(name)
}

func (m *captureManager) Start(durationS, maxMB int) (CaptureStatus, error) {
	if durationS <= 0 {
		durationS = captureDefaultDurationS
	}
	if durationS > captureMaxDurationS {
		durationS = captureMaxDurationS
	}
	if maxMB <= 0 {
		maxMB = captureDefaultMaxMB
	}
	if maxMB > captureMaxMaxMB {
		maxMB = captureMaxMaxMB
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return CaptureStatus{}, fmt.Errorf("create capture dir: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active {
		return m.statusLocked(), errors.New("capture already running")
	}
	name := "mcs-capture-" + time.Now().Format("20060102-150405") + ".pcap"
	path := filepath.Join(m.dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		// A capture in the same second is rare; retry with a suffix.
		name = strings.TrimSuffix(name, ".pcap") + "-1.pcap"
		path = filepath.Join(m.dir, name)
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	}
	if err != nil {
		return CaptureStatus{}, fmt.Errorf("create capture file: %w", err)
	}
	if err := writePCAPHeader(f); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return CaptureStatus{}, fmt.Errorf("write pcap header: %w", err)
	}

	m.file = f
	m.name = name
	m.started = time.Now()
	m.duration = durationS
	m.deadline = m.started.Add(time.Duration(durationS) * time.Second)
	m.maxBytes = int64(maxMB) << 20
	m.written = 0
	m.packets = 0
	m.packetID = 0
	m.tcpFlows = map[string]uint32{}
	m.active = true
	m.lastError = ""
	m.timer = time.AfterFunc(time.Duration(durationS)*time.Second, func() { m.Stop() })
	return m.statusLocked(), nil
}

func (m *captureManager) Stop() CaptureStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	return m.statusLocked()
}

func (m *captureManager) stopLocked() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	if m.file != nil {
		_ = m.file.Sync()
		_ = m.file.Close()
		m.file = nil
	}
	m.active = false
}

func (m *captureManager) Status() CaptureStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *captureManager) statusLocked() CaptureStatus {
	st := CaptureStatus{
		Active:    m.active,
		Name:      m.name,
		DurationS: m.duration,
		Packets:   m.packets,
		Bytes:     m.written,
		Error:     m.lastError,
	}
	if !m.started.IsZero() {
		st.StartedAt = m.started.Format(time.RFC3339)
	}
	return st
}

func (m *captureManager) Files() []CaptureFile {
	m.mu.Lock()
	activeName := ""
	if m.active {
		activeName = m.name
	}
	m.mu.Unlock()

	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil
	}
	files := make([]CaptureFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".pcap") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, CaptureFile{
			Name:      e.Name(),
			Size:      info.Size(),
			StartedAt: info.ModTime().Format(time.RFC3339),
			Active:    e.Name() == activeName,
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name > files[j].Name })
	return files
}

func (m *captureManager) FilePath(name string) (string, error) {
	if name == "" || filepath.Base(name) != name || !strings.HasSuffix(name, ".pcap") {
		return "", errors.New("invalid capture name")
	}
	path := filepath.Join(m.dir, name)
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	return path, nil
}

// Write records one RTP/RTCP packet as a synthetic Ethernet/IPv4/UDP frame.
// The payload is the plaintext RTP packet (after SRTP decryption, before
// re-encryption), so Wireshark can decode it directly.
func (m *captureManager) Write(srcIP string, srcPort int, dstIP string, dstPort int, payload []byte) {
	if len(payload) == 0 || srcPort <= 0 || dstPort <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active || m.file == nil {
		return
	}
	frame, err := buildPCAPFrame(srcIP, srcPort, dstIP, dstPort, payload, m.packetID)
	if err != nil {
		m.lastError = err.Error()
		return
	}
	m.writeRecordLocked(frame)
}

func (m *captureManager) isActive() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// WriteSIP records one SIP request or response. UDP is written as UDP;
// TCP/TLS/WSS is written as a synthetic TCP stream so the payload is still
// readable as plain SIP after TLS decryption.
func (m *captureManager) WriteSIP(msg sip.Message, inbound bool, network, source, destination string) {
	if msg == nil || !m.isActive() {
		return
	}
	raw := []byte(msg.String())
	if len(raw) == 0 {
		return
	}
	network = strings.ToUpper(strings.TrimSpace(network))
	fallbackPort := 5060
	if strings.Contains(network, "TLS") {
		fallbackPort = 5061
	}
	srcIP, srcPort, ok := parseSIPAddr(source, fallbackPort)
	if !ok {
		return
	}
	dstIP, dstPort, ok := parseSIPAddr(destination, fallbackPort)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active || m.file == nil {
		return
	}
	var frame []byte
	var err error
	if network == "UDP" || network == "" {
		frame, err = buildPCAPFrame(srcIP, srcPort, dstIP, dstPort, raw, m.packetID)
	} else {
		key := fmt.Sprintf("%s:%d>%s:%d", srcIP, srcPort, dstIP, dstPort)
		seq, ok := m.tcpFlows[key]
		if !ok {
			seq = uint32(time.Now().UnixNano())
		}
		frame, err = buildPCAPTCPFrame(srcIP, srcPort, dstIP, dstPort, raw, m.packetID, seq)
		if err == nil {
			m.tcpFlows[key] = seq + uint32(len(raw))
		}
	}
	if err != nil {
		m.lastError = err.Error()
		return
	}
	m.writeRecordLocked(frame)
}

func (m *captureManager) writeRecordLocked(frame []byte) {
	if !m.active || m.file == nil {
		return
	}
	if m.maxBytes > 0 && m.written+int64(len(frame))+16 > m.maxBytes {
		m.lastError = "capture size limit reached"
		m.stopLocked()
		return
	}
	m.packetID++
	now := time.Now()
	rec := make([]byte, 16+len(frame))
	binary.LittleEndian.PutUint32(rec[0:4], uint32(now.Unix()))
	binary.LittleEndian.PutUint32(rec[4:8], uint32(now.Nanosecond()/1000))
	binary.LittleEndian.PutUint32(rec[8:12], uint32(len(frame)))
	binary.LittleEndian.PutUint32(rec[12:16], uint32(len(frame)))
	copy(rec[16:], frame)
	if _, err := m.file.Write(rec); err != nil {
		m.lastError = err.Error()
		m.stopLocked()
		return
	}
	m.written += int64(len(rec))
	m.packets++
}

func parseSIPAddr(s string, fallbackPort int) (string, int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", 0, false
	}
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		host = strings.Trim(s, "[]")
		portStr = ""
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil {
		return "", 0, false
	}
	port := fallbackPort
	if portStr != "" {
		if n, err := net.LookupPort("udp", portStr); err == nil {
			port = n
		} else if n, err := parseInt(portStr); err == nil {
			port = n
		}
	}
	if port <= 0 {
		return "", 0, false
	}
	return ip.To4().String(), port, true
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func writePCAPHeader(f *os.File) error {
	h := make([]byte, 24)
	binary.LittleEndian.PutUint32(h[0:4], 0xa1b2c3d4) // magic
	binary.LittleEndian.PutUint16(h[4:6], 2)          // major
	binary.LittleEndian.PutUint16(h[6:8], 4)          // minor
	binary.LittleEndian.PutUint32(h[16:20], captureSnaplen)
	binary.LittleEndian.PutUint32(h[20:24], 1) // LINKTYPE_ETHERNET
	_, err := f.Write(h)
	return err
}

var captureSrcMAC = [6]byte{0x02, 0x4d, 0x43, 0x53, 0x00, 0x01}
var captureDstMAC = [6]byte{0x02, 0x4d, 0x43, 0x53, 0x00, 0x02}

func buildPCAPFrame(srcIP string, srcPort int, dstIP string, dstPort int, payload []byte, id uint16) ([]byte, error) {
	src := net.ParseIP(srcIP)
	dst := net.ParseIP(dstIP)
	if src == nil || dst == nil {
		return nil, errors.New("capture invalid IP")
	}
	src4 := src.To4()
	dst4 := dst.To4()
	if src4 == nil || dst4 == nil {
		return nil, errors.New("capture requires IPv4")
	}
	if len(payload) > 65507 {
		payload = payload[:65507]
	}
	frame := make([]byte, 14+20+8+len(payload))
	copy(frame[0:6], captureDstMAC[:])
	copy(frame[6:12], captureSrcMAC[:])
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	ip := frame[14:34]
	ip[0] = 0x45
	ip[1] = 0
	binary.BigEndian.PutUint16(ip[2:4], uint16(20+8+len(payload)))
	binary.BigEndian.PutUint16(ip[4:6], id)
	binary.BigEndian.PutUint16(ip[6:8], 0x4000) // DF
	ip[8] = 64
	ip[9] = 17 // UDP
	copy(ip[12:16], src4)
	copy(ip[16:20], dst4)
	binary.BigEndian.PutUint16(ip[10:12], ipv4Checksum(ip))
	udp := frame[34:42]
	binary.BigEndian.PutUint16(udp[0:2], uint16(srcPort))
	binary.BigEndian.PutUint16(udp[2:4], uint16(dstPort))
	binary.BigEndian.PutUint16(udp[4:6], uint16(8+len(payload)))
	// IPv4 UDP checksum 0 means "not computed" and is valid.
	copy(frame[42:], payload)
	return frame, nil
}

func buildPCAPTCPFrame(srcIP string, srcPort int, dstIP string, dstPort int, payload []byte, id uint16, seq uint32) ([]byte, error) {
	src := net.ParseIP(srcIP)
	dst := net.ParseIP(dstIP)
	if src == nil || dst == nil || src.To4() == nil || dst.To4() == nil {
		return nil, errors.New("capture invalid IP")
	}
	src4, dst4 := src.To4(), dst.To4()
	if len(payload) > 65495 {
		payload = payload[:65495]
	}
	frame := make([]byte, 14+20+20+len(payload))
	copy(frame[0:6], captureDstMAC[:])
	copy(frame[6:12], captureSrcMAC[:])
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	ip := frame[14:34]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(20+20+len(payload)))
	binary.BigEndian.PutUint16(ip[4:6], id)
	binary.BigEndian.PutUint16(ip[6:8], 0x4000)
	ip[8] = 64
	ip[9] = 6 // TCP
	copy(ip[12:16], src4)
	copy(ip[16:20], dst4)
	binary.BigEndian.PutUint16(ip[10:12], ipv4Checksum(ip))
	tcp := frame[34:54]
	binary.BigEndian.PutUint16(tcp[0:2], uint16(srcPort))
	binary.BigEndian.PutUint16(tcp[2:4], uint16(dstPort))
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	binary.BigEndian.PutUint32(tcp[8:12], 0)
	tcp[12] = 5 << 4
	tcp[13] = 0x18 // PSH|ACK
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	binary.BigEndian.PutUint16(tcp[18:20], 0)
	copy(frame[54:], payload)
	binary.BigEndian.PutUint16(tcp[16:18], tcpChecksum(src4, dst4, frame[34:]))
	return frame, nil
}

func tcpChecksum(src, dst []byte, segment []byte) uint16 {
	var sum uint32
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
		}
		if len(b)%2 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	add(src)
	add(dst)
	sum += 6 // protocol TCP
	sum += uint32(len(segment))
	add(segment)
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

func ipv4Checksum(h []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(h[i : i+2]))
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}
