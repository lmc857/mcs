package sipserver

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"mcs/internal/config"
	"mcs/internal/license"
	"mcs/internal/store"
	"mcs/internal/tts"
)

const allowedMethods = "INVITE, ACK, CANCEL, BYE, REGISTER, OPTIONS, INFO"

// serverName is set from the build version before the SIP stack starts.
// The default is deliberately version-less; cmd/mcs calls SetVersion.
var serverName = "MCS/dev"

// SetVersion sets the Server/User-Agent token, e.g. "0.16.3".
func SetVersion(version string) {
	version = strings.TrimSpace(version)
	if version == "" {
		version = "dev"
	}
	serverName = "MCS/" + safeSIPValue(version)
}

// safeSIPValue removes characters that would terminate a SIP header line.
// Configuration values are validated at the edge too; this is defense in depth.
func safeSIPValue(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, s)
}

// Server owns the SIP stack: registration plus the M0 B2BUA call engine.
type Server struct {
	ua              *sipgo.UserAgent
	srv             *sipgo.Server
	client          *sipgo.Client
	dua             *sipgo.DialogUA
	store           *store.Store
	auth            *Authenticator
	log             *slog.Logger
	domain          string
	advertise       string
	advertiseHost   string
	advertisePort   string
	sipUDPPort      string
	sipTCPPort      string
	sipTLSPort      string
	dataDir         string
	cdr             *store.CDRStore
	alarms          *store.AlarmStore
	alarmCfg        config.AlarmConfig
	registrationCfg config.RegistrationConfig
	hbMu            sync.Mutex
	hbFailures      map[string]int
	broadcastCfg    config.BroadcastConfig
	pagingCfg       config.PagingConfig
	license         *license.Manager
	audioMu         sync.RWMutex
	conferenceAudio config.ConferenceAudioConfig
	mediaTranscode  bool
	zonesMu         sync.RWMutex
	zones           []zone
	srtpMode        string
	webrtcCfg       config.WebRTCConfig
	ttsMu           sync.RWMutex
	ttsCfg          config.TTSConfig
	ttsClient       *tts.Client
	media           *mediaLibrary
	capture         *captureManager
	schedules       *scheduleStore
	bc              *broadcastManager
	conference      *conferenceManager
	calls           *callRegistry
	events          *eventBus
	pagingMu        sync.Mutex
	paging          map[string]*pagingSession
}

// Options carries the runtime configuration for the SIP server.
type Options struct {
	Domain          string
	Advertise       string
	SIPUDP          string
	SIPTCP          string
	SIPTLS          string
	DataDir         string
	Alarm           config.AlarmConfig
	Registration    config.RegistrationConfig
	Broadcast       config.BroadcastConfig
	Paging          config.PagingConfig
	Conference      config.ConferenceConfig
	License         *license.Manager
	Media           config.MediaConfig
	TTS             config.TTSConfig
	Zones           []config.ZoneConfig
	SRTPMode        string
	TLSClientConfig *tls.Config
	WebRTC          config.WebRTCConfig
}

func captureLocalSIPAddr(network string, opts Options) string {
	host, port, err := net.SplitHostPort(opts.Advertise)
	if err != nil || host == "" {
		host = "0.0.0.0"
	}
	if port == "" {
		port = "5060"
	}
	if strings.Contains(strings.ToUpper(network), "TLS") {
		if _, p, err := net.SplitHostPort(opts.SIPTLS); err == nil && p != "" {
			port = p
		}
	} else if _, p, err := net.SplitHostPort(opts.SIPUDP); err == nil && p != "" {
		port = p
	}
	return net.JoinHostPort(host, port)
}

func New(st *store.Store, auth *Authenticator, cdr *store.CDRStore, alarms *store.AlarmStore, opts Options, log *slog.Logger) (*Server, error) {
	captureMgr := newCaptureManager(opts.DataDir)
	uaOpts := []sipgo.UserAgentOption{sipgo.WithUserAgent(serverName)}
	if opts.TLSClientConfig != nil {
		uaOpts = append(uaOpts, sipgo.WithUserAgenTLSConfig(opts.TLSClientConfig))
	}
	sip.SetMessageTraceHook(func(msg sip.Message, inbound bool, network, source, destination string) {
		local := captureLocalSIPAddr(network, opts)
		if inbound {
			if destination == "" {
				destination = local
			}
		} else if source == "" {
			source = local
		}
		if source == "" {
			source = local
		}
		if destination == "" {
			destination = local
		}
		captureMgr.WriteSIP(msg, inbound, network, source, destination)
	})
	ua, err := sipgo.NewUA(uaOpts...)
	if err != nil {
		return nil, fmt.Errorf("sip ua: %w", err)
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		_ = ua.Close()
		return nil, fmt.Errorf("sip server: %w", err)
	}
	client, err := sipgo.NewClient(ua, sipgo.WithClientLogger(log))
	if err != nil {
		_ = ua.Close()
		return nil, fmt.Errorf("sip client: %w", err)
	}
	advHost, advPort, err := splitHostPort(opts.Advertise)
	if err != nil {
		_ = ua.Close()
		return nil, err
	}
	dua := &sipgo.DialogUA{
		Client: client,
		ContactHDR: sip.ContactHeader{Address: sip.Uri{
			Scheme: "sip", User: "mcs", Host: advHost, Port: advPort,
		}},
	}
	advHost = safeSIPValue(advHost)
	pagingCfg := opts.Paging
	s := &Server{
		ua: ua, srv: srv, client: client, dua: dua, store: st, auth: auth,
		log: log, domain: safeSIPValue(opts.Domain), advertise: opts.Advertise, advertiseHost: advHost, advertisePort: strconv.Itoa(advPort),
		sipUDPPort: portOf(opts.SIPUDP), sipTCPPort: portOf(opts.SIPTCP), sipTLSPort: portOf(opts.SIPTLS),
		dataDir: opts.DataDir, cdr: cdr, alarms: alarms, alarmCfg: opts.Alarm,
		registrationCfg: opts.Registration,
		hbFailures:      map[string]int{},
		broadcastCfg:    opts.Broadcast,
		pagingCfg:       pagingCfg,
		license:         opts.License,
		conferenceAudio: config.NormalizeConferenceAudio(opts.Conference.Audio),
		mediaTranscode:  opts.Media.Transcode,
		zones:           buildZones(opts.Zones, st),
		srtpMode:        opts.SRTPMode,
		webrtcCfg:       opts.WebRTC,
		ttsCfg:          opts.TTS,
		ttsClient: tts.NewFromConfig(tts.Config{
			Provider: opts.TTS.Provider, BaseURL: opts.TTS.BaseURL, APIKey: opts.TTS.APIKey,
			Model: opts.TTS.Model, VoiceZH: opts.TTS.VoiceZH, VoiceEN: opts.TTS.VoiceEN,
			Timeout: time.Duration(opts.TTS.TimeoutS) * time.Second,
		}, filepath.Join(opts.DataDir, "audio", "tts")),
		media:     newMediaLibrary(opts.DataDir),
		capture:   captureMgr,
		schedules: newScheduleStore(opts.DataDir),
		bc:        newBroadcastManager(),
		calls:     newCallRegistry(), events: newEventBus(),
		paging: map[string]*pagingSession{},
	}
	s.conference = newConferenceManager(s, opts.Conference)
	srv.OnRegister(s.onRegister)
	srv.OnOptions(s.onOptions)
	srv.OnInvite(s.handleInvite)
	srv.OnAck(s.handleAck)
	srv.OnBye(s.handleBye)
	srv.OnCancel(s.handleCancel)
	srv.OnInfo(s.handleInfo)
	srv.OnNoRoute(s.onNoRoute)
	return s, nil
}

// Serve blocks until ctx is cancelled.
func (s *Server) MediaTranscode() bool { return s.mediaTranscode }

func (s *Server) TTSClient() *tts.Client {
	s.ttsMu.RLock()
	defer s.ttsMu.RUnlock()
	return s.ttsClient
}

func (s *Server) TTSConfig() config.TTSConfig {
	s.ttsMu.RLock()
	defer s.ttsMu.RUnlock()
	return s.ttsCfg
}

func (s *Server) SetTTS(cfg config.TTSConfig) error {
	if cfg.Provider == "" {
		cfg.Provider = "openai"
	}
	if cfg.Provider != "openai" && cfg.Provider != "minimax" {
		return fmt.Errorf("tts provider must be openai or minimax")
	}
	if cfg.TimeoutS <= 0 {
		cfg.TimeoutS = 30
	}
	client := tts.NewFromConfig(tts.Config{
		Provider: cfg.Provider, BaseURL: cfg.BaseURL, APIKey: cfg.APIKey,
		Model: cfg.Model, VoiceZH: cfg.VoiceZH, VoiceEN: cfg.VoiceEN,
		Timeout: time.Duration(cfg.TimeoutS) * time.Second,
	}, filepath.Join(s.dataDir, "audio", "tts"))
	s.ttsMu.Lock()
	s.ttsCfg = cfg
	s.ttsClient = client
	s.ttsMu.Unlock()
	s.log.Info("tts config updated", "provider", cfg.Provider, "base_url", cfg.BaseURL, "model", cfg.Model, "voice_zh", cfg.VoiceZH, "voice_en", cfg.VoiceEN)
	return nil
}

func (s *Server) Serve(ctx context.Context, addr string) error {
	s.log.Info("sip listening", "transport", "udp", "addr", addr, "domain", s.domain)
	return s.srv.ListenAndServe(ctx, "udp", addr)
}

// ServeTCP listens for cleartext SIP over TCP.
func (s *Server) ServeTCP(ctx context.Context, addr string) error {
	s.log.Info("sip listening", "transport", "tcp", "addr", addr, "domain", s.domain)
	return s.srv.ListenAndServe(ctx, "tcp", addr)
}

// ServeTLS listens for SIP over TLS using PEM cert/key files.
func (s *Server) ServeTLS(ctx context.Context, addr, certFile, keyFile string) error {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return fmt.Errorf("load tls cert: %w", err)
	}
	conf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	s.log.Info("sip listening", "transport", "tls", "addr", addr, "domain", s.domain)
	return s.srv.ListenAndServeTLS(ctx, "tcp", addr, conf)
}

func (s *Server) Close() error {
	if s.srv != nil {
		_ = s.srv.Close()
	}
	if s.ua != nil {
		return s.ua.Close()
	}
	return nil
}

func (s *Server) onRegister(req *sip.Request, tx sip.ServerTransaction) {
	if s.rejectUnsupportedRequire(req, tx) {
		return
	}
	ext := aor(req)
	if ext == "" {
		s.respond(req, tx, 400, "Bad Request")
		return
	}
	authHeader := req.GetHeader("Authorization")
	s.log.Info("register attempt", "ext", ext, "source", req.Source(), "authorized", authHeader != nil)
	if authHeader == nil {
		s.challenge(req, tx, false)
		return
	}
	password, ok := s.store.Password(ext)
	if !ok {
		s.log.Warn("register unknown ext", "ext", ext, "source", req.Source())
		s.respond(req, tx, 403, "Forbidden")
		return
	}
	authorized, stale := s.auth.Verify(authHeader.Value(), req.Method.String(), req.Recipient.String(), ext, password)
	if !authorized {
		ap := ParseAuthorization(authHeader.Value())
		s.log.Warn("register auth failed",
			"ext", ext, "source", req.Source(), "stale_nonce", stale,
			"auth_user", ap["username"], "auth_realm", ap["realm"],
			"auth_uri", ap["uri"], "request_uri", req.Recipient.String(),
			"auth_algorithm", ap["algorithm"], "auth_qop", ap["qop"], "expected_realm", s.auth.Realm)
		s.challenge(req, tx, stale)
		return
	}

	contactHeader := req.GetHeader("Contact")
	if contactHeader == nil {
		// RFC 3261 10.2.3: a REGISTER without Contact queries the current
		// bindings, and the 200 OK must enumerate them.
		s.respondRegisterBindings(req, tx, ext)
		return
	}
	wildcard := strings.TrimSpace(contactHeader.Value()) == "*"
	if ch, ok := contactHeader.(*sip.ContactHeader); ok {
		wildcard = ch.Address.Wildcard
	}
	if wildcard {
		// RFC 3261 10.2.2: Contact:* is only valid with Expires: 0 and must
		// not be combined with other Contact values.
		if len(req.GetHeaders("Contact")) != 1 || !wildcardUnregisterAllowed(req) {
			s.respond(req, tx, 400, "Bad Request")
			return
		}
		s.store.Unregister(ext)
		s.resetHeartbeat(ext)
		s.log.Info("unregistered all bindings", "ext", ext, "source", req.Source())
		s.emit("device.unregistered", map[string]any{"ext": ext, "source": req.Source()})
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		return
	}

	ttl, hasContact, specified, err := registrationTTL(req)
	if err != nil {
		s.log.Warn("register invalid expires", "ext", ext, "source", req.Source(), "error", err)
		s.respond(req, tx, 400, "Bad Request")
		return
	}
	if !hasContact {
		s.respondRegisterBindings(req, tx, ext)
		return
	}
	maxTTL := s.registrationCfg.MaxExpiresS
	if maxTTL <= 0 {
		maxTTL = 300
	}
	defaultTTL := s.registrationCfg.DefaultExpiresS
	if defaultTTL <= 0 {
		defaultTTL = maxTTL
	}
	if !specified {
		ttl = defaultTTL
	}
	if ttl > maxTTL {
		ttl = maxTTL
	}
	if ttl <= 0 {
		s.store.Unregister(ext)
		s.resetHeartbeat(ext)
		s.log.Info("unregistered", "ext", ext, "source", req.Source())
		s.emit("device.unregistered", map[string]any{"ext": ext, "source": req.Source()})
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		return
	}

	if s.license != nil && s.license.MaxPhones() > 0 {
		view, known := s.store.Get(ext)
		if !known || !view.Online {
			_, online := s.store.Count()
			if online >= s.license.MaxPhones() {
				s.log.Warn("register license limit", "ext", ext, "online", online, "max_phones", s.license.MaxPhones())
				res := sip.NewResponseFromRequest(req, 503, "Service Unavailable", nil)
				res.AppendHeader(sip.NewHeader("Retry-After", "30"))
				res.AppendHeader(sip.NewHeader("Server", serverName))
				_ = tx.Respond(res)
				return
			}
		}
	}
	contact := contactHeader.Value()
	if contacts := req.GetHeaders("Contact"); len(contacts) > 1 {
		s.log.Warn("multiple contacts unsupported, only the first binding is stored", "ext", ext, "contacts", len(contacts))
	}
	respContact, err := contactHeaderWithExpires(contact, ttl)
	if err != nil {
		s.log.Warn("register invalid contact", "ext", ext, "contact", contact, "error", err)
		s.respond(req, tx, 400, "Bad Request")
		return
	}
	src := req.Source()
	ua := headerValue(req, "User-Agent")
	model := headerValue(req, "X-MCS-Model")
	firmware := headerValue(req, "X-MCS-Firmware")
	if !s.store.Register(ext, contact, src, strings.ToLower(req.Transport()), ua, model, firmware, time.Duration(ttl)*time.Second) {
		s.respond(req, tx, 403, "Forbidden")
		return
	}
	s.resetHeartbeat(ext)
	s.log.Info("registered", "ext", ext, "contact", contact, "source", src, "ttl", ttl, "model", model, "firmware", firmware)
	s.emit("device.registered", map[string]any{
		"ext": ext, "contact": contact, "source": src, "model": model, "firmware": firmware,
	})

	// RFC 3261 10.3 step 8: the 200 OK must carry the binding with the
	// expiration selected by the registrar, not the value requested by the UA.
	res := sip.NewResponseFromRequest(req, 200, "OK", nil)
	res.AppendHeader(respContact)
	_ = tx.Respond(res)
}

// respondRegisterBindings answers a REGISTER query with all current bindings.
func (s *Server) respondRegisterBindings(req *sip.Request, tx sip.ServerTransaction, ext string) {
	res := sip.NewResponseFromRequest(req, 200, "OK", nil)
	if contact, ttl, ok := s.store.Binding(ext); ok {
		if ch, err := contactHeaderWithExpires(contact, ttl); err == nil {
			res.AppendHeader(ch)
		} else {
			s.log.Warn("register binding response failed", "ext", ext, "contact", contact, "error", err)
		}
	}
	_ = tx.Respond(res)
}

func (s *Server) onOptions(req *sip.Request, tx sip.ServerTransaction) {
	if s.rejectUnsupportedRequire(req, tx) {
		return
	}
	res := sip.NewResponseFromRequest(req, 200, "OK", nil)
	res.AppendHeader(sip.NewHeader("Allow", s.allowHeader()))
	res.AppendHeader(sip.NewHeader("Accept", "application/sdp"))
	res.AppendHeader(sip.NewHeader("Accept-Encoding", "identity"))
	res.AppendHeader(sip.NewHeader("Accept-Language", "en"))
	res.AppendHeader(sip.NewHeader("Supported", ""))
	res.AppendHeader(sip.NewHeader("Server", serverName))
	_ = tx.Respond(res)
}

func (s *Server) onNoRoute(req *sip.Request, tx sip.ServerTransaction) {
	s.log.Info("unsupported method", "method", req.Method.String(), "source", req.Source())
	res := sip.NewResponseFromRequest(req, 405, "Method Not Allowed", nil)
	res.AppendHeader(sip.NewHeader("Allow", s.allowHeader()))
	res.AppendHeader(sip.NewHeader("Server", serverName))
	_ = tx.Respond(res)
}

func (s *Server) challenge(req *sip.Request, tx sip.ServerTransaction, stale bool) {
	res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
	res.AppendHeader(sip.NewHeader("WWW-Authenticate", s.auth.Challenge(stale)))
	res.AppendHeader(sip.NewHeader("Server", serverName))
	_ = tx.Respond(res)
}

// allowHeader derives Allow from the methods actually registered with sipgo.
func (s *Server) allowHeader() string {
	methods := s.srv.RegisteredMethods()
	if len(methods) == 0 {
		return allowedMethods
	}
	sort.Strings(methods)
	return strings.Join(methods, ", ")
}

// rejectUnsupportedRequire implements RFC 3261 8.2.2.3 for the extensions
// this server does not implement. It returns true when it has responded 420.
func (s *Server) rejectUnsupportedRequire(req *sip.Request, tx sip.ServerTransaction) bool {
	var unsupported []string
	for _, h := range req.GetHeaders("Require") {
		for _, tag := range strings.Split(h.Value(), ",") {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				unsupported = append(unsupported, tag)
			}
		}
	}
	if len(unsupported) == 0 {
		return false
	}
	res := sip.NewResponseFromRequest(req, 420, "Bad Extension", nil)
	res.AppendHeader(sip.NewHeader("Unsupported", strings.Join(unsupported, ", ")))
	res.AppendHeader(sip.NewHeader("Server", serverName))
	_ = tx.Respond(res)
	return true
}

func isSDPContentType(req *sip.Request) bool {
	h := req.GetHeader("Content-Type")
	if h == nil {
		return true // be lenient with older devices that omit Content-Type
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(h.Value())), "application/sdp")
}

func (s *Server) respond(req *sip.Request, tx sip.ServerTransaction, code int, reason string) {
	res := sip.NewResponseFromRequest(req, code, reason, nil)
	res.AppendHeader(sip.NewHeader("Server", serverName))
	_ = tx.Respond(res)
}

// aor returns the To user part, falling back to From.
func aor(req *sip.Request) string {
	if to := req.To(); to != nil && to.Address.User != "" {
		return to.Address.User
	}
	if from := req.From(); from != nil {
		return from.Address.User
	}
	return ""
}

// registrationTTL extracts the requested expiration interval. RFC 3261
// section 10.3 step 7 gives the Contact "expires" parameter precedence over
// the Expires header field. specified is false when the UA did not request a
// value and the registrar should use its local default.
func registrationTTL(req *sip.Request) (ttl int, hasContact, specified bool, err error) {
	contact := req.GetHeader("Contact")
	if contact == nil {
		return 0, false, false, nil
	}
	hasContact = true
	if ch, ok := contact.(*sip.ContactHeader); ok {
		if v, ok := paramValueCI(ch.Params, "expires"); ok {
			n, parseErr := strconv.Atoi(strings.TrimSpace(v))
			if parseErr != nil || n < 0 {
				return 0, true, false, fmt.Errorf("invalid Contact expires %q", v)
			}
			return n, true, true, nil
		}
	}
	if exp := req.GetHeader("Expires"); exp != nil {
		raw := strings.TrimSpace(exp.Value())
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < 0 {
			return 0, true, false, fmt.Errorf("invalid Expires %q", raw)
		}
		return n, true, true, nil
	}
	return 0, true, false, nil
}

func paramValueCI(params sip.HeaderParams, key string) (string, bool) {
	for _, kv := range params {
		if strings.EqualFold(kv.K, key) {
			return kv.V, true
		}
	}
	return "", false
}

func setParamCI(params *sip.HeaderParams, key, value string) {
	filtered := (*params)[:0]
	for _, kv := range *params {
		if !strings.EqualFold(kv.K, key) {
			filtered = append(filtered, kv)
		}
	}
	*params = append(filtered, sip.HeaderKV{K: key, V: value})
}

func wildcardUnregisterAllowed(req *sip.Request) bool {
	exp := req.GetHeader("Expires")
	return exp != nil && strings.TrimSpace(exp.Value()) == "0"
}

// contactHeaderWithExpires builds a response Contact with the expiration
// selected by the registrar, preserving other Contact parameters.
func contactHeaderWithExpires(contact string, ttl int) (*sip.ContactHeader, error) {
	var uri sip.Uri
	var params sip.HeaderParams
	display, err := sip.ParseAddressValue(contact, &uri, &params)
	if err != nil {
		return nil, err
	}
	setParamCI(&params, "expires", strconv.Itoa(ttl))
	return &sip.ContactHeader{DisplayName: display, Address: uri, Params: params}, nil
}

func headerValue(req *sip.Request, name string) string {
	if h := req.GetHeader(name); h != nil {
		return strings.TrimSpace(h.Value())
	}
	return ""
}

func (s *Server) ConferenceAudio() config.ConferenceAudioConfig {
	s.audioMu.RLock()
	defer s.audioMu.RUnlock()
	return s.conferenceAudio
}

func (s *Server) SetConferenceAudio(c config.ConferenceAudioConfig) error {
	c = config.NormalizeConferenceAudio(c)
	if err := config.ValidateConferenceAudio(c); err != nil {
		return err
	}
	s.audioMu.Lock()
	s.conferenceAudio = c
	s.audioMu.Unlock()
	return nil
}

func portOf(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return port
}

// transportForView determines the transport used to reach a registered device.
// A Contact with sips: always means TLS; otherwise the transport parameter and
// the transport observed at REGISTER time are used.
func transportForView(v store.View, uri sip.Uri) string {
	if strings.EqualFold(uri.Scheme, "sips") {
		return "tls"
	}
	if tp, ok := uri.UriParams.Get("transport"); ok && tp != "" {
		return strings.ToLower(tp)
	}
	if v.Transport != "" {
		return strings.ToLower(v.Transport)
	}
	return "udp"
}

func (s *Server) contactForTransport(transport string) *sip.ContactHeader {
	t := strings.ToLower(strings.TrimSpace(transport))
	scheme := "sip"
	port := s.advertisePort
	switch t {
	case "tls":
		scheme = "sips"
		if s.sipTLSPort != "" {
			port = s.sipTLSPort
		}
	case "tcp":
		if s.sipTCPPort != "" {
			port = s.sipTCPPort
		}
	case "udp", "":
		t = "udp"
		if s.sipUDPPort != "" {
			port = s.sipUDPPort
		}
	}
	uri := sip.Uri{Scheme: scheme, User: "mcs", Host: s.advertiseHost}
	if port != "" {
		if n, err := strconv.Atoi(port); err == nil {
			uri.Port = n
		}
	}
	params := sip.NewParams()
	params.Add("transport", t)
	uri.UriParams = params
	return &sip.ContactHeader{Address: uri}
}

// respondSDPWithContact answers an incoming dialog with a Contact header that
// matches the transport used by that incoming request.
func (s *Server) respondSDPWithContact(dss *sipgo.DialogServerSession, sdp []byte) error {
	res := sip.NewSDPResponseFromRequest(dss.InviteRequest, sdp)
	res.AppendHeader(s.contactForTransport(dss.InviteRequest.Transport()))
	return dss.WriteResponse(res)
}
