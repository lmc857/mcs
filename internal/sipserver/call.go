package sipserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"mcs/internal/store"
)

type CallView struct {
	CallID    string `json:"call_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	State     string `json:"state"`
	StartedAt string `json:"started_at"`
	Video     bool   `json:"video"`
	Alarm     bool   `json:"alarm"`
}

type alarmTarget struct {
	view      store.View
	level     int
	levelName string
	timeout   time.Duration
}

type call struct {
	id           string
	aCallID      string
	bCallID      string
	from         string
	to           string
	a            *sipgo.DialogServerSession
	b            *sipgo.DialogClientSession
	relayA       *relay
	relayB       *relay
	videoA       *relay
	videoB       *relay
	audioTap     *mediaTap
	videoTap     *mediaTap
	rec          *recorder
	codecA       string
	codecB       string
	audioPT      uint8
	startAt      time.Time
	answerAt     time.Time
	ackAt        time.Time
	lateAnswerCh chan []byte
	result       string
	lastCode     int
	lastReason   string
	lastError    string
	targets      []alarmTarget
	attempt      int
	level        int
	alarmID      string
	ctx          context.Context
	cancel       context.CancelFunc
	once         sync.Once
	stateMu      sync.RWMutex
	server       *Server
}

type callRegistry struct {
	mu sync.RWMutex
	m  map[string]*call
}

func newCallRegistry() *callRegistry { return &callRegistry{m: map[string]*call{}} }

func (r *callRegistry) add(c *call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.aCallID != "" {
		r.m[c.aCallID] = c
	}
	if c.bCallID != "" {
		r.m[c.bCallID] = c
	}
}

func (r *callRegistry) addID(id string, c *call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[id] = c
}

func (r *callRegistry) removeID(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, id)
}

func (r *callRegistry) get(id string) *call {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.m[id]
}

func (r *callRegistry) remove(c *call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, c.aCallID)
	delete(r.m, c.bCallID)
}

func (r *callRegistry) getByID(id string) *call {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := map[*call]bool{}
	for _, c := range r.m {
		if !seen[c] {
			seen[c] = true
			if c.id == id {
				return c
			}
		}
	}
	return nil
}

func (r *callRegistry) list() []*call {
	r.mu.RLock()
	defer r.mu.RUnlock()
	seen := map[*call]bool{}
	out := make([]*call, 0, len(r.m))
	for _, c := range r.m {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

var callSeq atomic.Uint64

func (s *Server) handleInvite(req *sip.Request, tx sip.ServerTransaction) {
	if s.rejectUnsupportedRequire(req, tx) {
		return
	}
	if len(req.Body()) > 0 && !isSDPContentType(req) {
		res := sip.NewResponseFromRequest(req, 415, "Unsupported Media Type", nil)
		res.AppendHeader(sip.NewHeader("Accept", "application/sdp"))
		res.AppendHeader(sip.NewHeader("Server", serverName))
		_ = tx.Respond(res)
		return
	}
	// A To-tag means this is an in-dialog INVITE (re-INVITE). MCS currently
	// does not renegotiate media, so reject it explicitly instead of treating
	// the Contact user ("mcs") as a new call target and returning 404.
	if _, err := sip.DialogIDFromRequestUAS(req); err == nil {
		if s.hasSIPDialog(req) {
			s.log.Info("re-invite rejected", "call_id", req.CallID().Value(), "source", req.Source())
			s.respond(req, tx, 488, "Not Acceptable Here")
			return
		}
		s.log.Info("unknown in-dialog invite", "call_id", req.CallID().Value(), "source", req.Source())
		s.respond(req, tx, 481, "Call/Transaction Does Not Exist")
		return
	}
	from := ""
	if f := req.From(); f != nil {
		from = f.Address.User
	}
	to := req.Recipient.User
	if room, ok := s.conference.find(to); ok {
		s.handleConferenceInvite(req, tx, room)
		return
	}
	if z, ok := s.findZoneByDial(to); ok {
		s.handlePagingInvite(req, tx, z)
		return
	}
	targets := s.resolveTargets(to, from)
	if len(targets) == 0 {
		// Distinguish "no such extension" (404) from "known but offline"
		// (480, RFC 3261 21.4.17) and an alarm number with no available
		// operator (480).
		if _, known := s.store.Get(to); known || s.isAlarm(to) {
			s.respond(req, tx, 480, "Temporarily Unavailable")
			s.log.Info("invite rejected: target offline", "from", from, "to", to)
		} else {
			s.respond(req, tx, 404, "Not Found")
			s.log.Info("invite rejected: target not found", "from", from, "to", to)
		}
		return
	}
	body := req.Body()
	if len(body) == 0 {
		if s.srtpMode == "required" {
			s.respond(req, tx, 488, "SRTP Not Supported Here")
			return
		}
		s.handleLateOfferInvite(req, tx, from, to, targets)
		return
	}
	offer := parseSDP(body)
	if !offer.HasAudio || offer.AudioPort == 0 {
		s.respond(req, tx, 488, "Not Acceptable Here")
		return
	}
	if offer.HasIPv6 || offer.BadPayloadType || offer.AudioLines > 1 || offer.VideoLines > 1 {
		s.respond(req, tx, 488, "Multiple or IPv6 Media Not Supported")
		return
	}
	if err := s.checkSRTPPolicy(offer); err != nil {
		s.respond(req, tx, 488, err.Error())
		return
	}
	dss, err := s.dua.ReadInvite(req, tx)
	if err != nil {
		s.log.Warn("read invite", "error", err, "from", from)
		s.respond(req, tx, 400, "Bad Request")
		return
	}
	copyInviteToTag(req, dss)
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	c := &call{
		id:      fmt.Sprintf("mcs-%d-%d", now.UnixNano(), callSeq.Add(1)),
		aCallID: dss.InviteRequest.CallID().Value(),
		from:    from,
		to:      targets[0].view.Ext,
		a:       dss,
		startAt: now,
		targets: targets,
		ctx:     ctx,
		cancel:  cancel,
		server:  s,
	}
	s.calls.add(c)
	// sipgo's transaction layer handles a CANCEL that matches this INVITE
	// transaction itself (200 for CANCEL + 487 for INVITE) and never calls
	// srv.OnCancel. ReadInvite ends the dialog context in that case, so use it
	// to cancel the call and let tryTarget send CANCEL/BYE to the B-leg.
	go func() {
		select {
		case <-dss.Context().Done():
			c.cancel()
		case <-ctx.Done():
		}
	}()

	if s.isAlarm(to) {
		ev := s.alarms.Create(store.Alarm{
			CallID: c.id, From: from, To: targets[0].view.Ext, AlarmNumber: to,
			DeviceName: targets[0].view.Name, Zone: targets[0].view.Zone,
			State: "ringing", Level: targets[0].level, LevelName: targets[0].levelName,
			StartedAt: now.Format(time.RFC3339),
		})
		c.alarmID = ev.ID
		s.emit("alarm.created", map[string]any{
			"alarm_id": ev.ID, "call_id": c.id, "from": from, "to": targets[0].view.Ext,
			"alarm_number": to, "device_name": targets[0].view.Name, "zone": targets[0].view.Zone,
			"level": targets[0].level, "level_name": targets[0].levelName,
			"started_at": now.Format(time.RFC3339),
		})
	}
	s.log.Info("call incoming", "call_id", c.id, "from", from, "to", c.to, "targets", len(targets), "source", req.Source())
	s.emit("call.incoming", CallView{CallID: c.id, From: from, To: c.to, State: "ringing", StartedAt: now.Format(time.RFC3339)})
	_ = dss.Respond(100, "Trying", nil)
	// Keep the INVITE transaction alive until the call ends: sipgo terminates
	// the server transaction as soon as the handler returns.
	s.bridge(c, offer)
}

// copyInviteToTag copies the UAS To-tag from the dialog back onto the original
// request. sipgo builds the transaction-layer 487 from tx.origin; without this
// the 487 would carry a different To-tag than the 100/180/200 responses.
func copyInviteToTag(req *sip.Request, dss *sipgo.DialogServerSession) {
	if req == nil || req.To() == nil || dss == nil || dss.InviteRequest == nil || dss.InviteRequest.To() == nil {
		return
	}
	if tag, ok := dss.InviteRequest.To().Params.Get("tag"); ok {
		req.To().Params.Add("tag", tag)
	}
}

// hasSIPDialog reports whether the request's dialog ID matches a known call,
// conference participant or paging session. A-leg/Conference dialogs use the
// UAS role; the B-leg of a B2BUA call uses the UAC role.
func (s *Server) hasSIPDialog(req *sip.Request) bool {
	callID := req.CallID().Value()
	if id, err := sip.DialogIDFromRequestUAS(req); err == nil {
		for _, c := range s.calls.list() {
			c.stateMu.RLock()
			a := c.a
			c.stateMu.RUnlock()
			if a != nil && a.ID == id {
				return true
			}
		}
		if p := s.conference.byCallID(callID); p != nil && p.dss != nil && p.dss.ID == id {
			return true
		}
		if ps := s.pagingGet(callID); ps != nil && ps.dss != nil && ps.dss.ID == id {
			return true
		}
	}
	if id, err := sip.DialogIDFromRequestUAC(req); err == nil {
		for _, c := range s.calls.list() {
			c.stateMu.RLock()
			b := c.b
			c.stateMu.RUnlock()
			if b != nil && b.ID == id {
				return true
			}
		}
	}
	return false
}

func (s *Server) isAlarm(to string) bool {
	return to == s.alarmCfg.Number || strings.HasPrefix(to, "8")
}

func (s *Server) resolveTargets(to, from string) []alarmTarget {
	if s.isAlarm(to) {
		var out []alarmTarget
		seen := map[string]bool{}
		for lvl, level := range s.alarmCfg.Levels {
			timeout := time.Duration(level.TimeoutS) * time.Second
			if timeout <= 0 {
				timeout = 20 * time.Second
			}
			for _, ext := range level.Members {
				if ext == from || seen[ext] {
					continue
				}
				if v, ok := s.store.Get(ext); ok && v.Online {
					out = append(out, alarmTarget{view: v, level: lvl, levelName: level.Name, timeout: timeout})
					seen[ext] = true
				}
			}
		}
		if len(out) == 0 {
			for _, v := range s.store.List() {
				if v.Online && v.Ext != from {
					out = append(out, alarmTarget{view: v, level: 0, levelName: "默认值班", timeout: 20 * time.Second})
					break
				}
			}
		}
		return out
	}
	if v, ok := s.store.Get(to); ok && v.Online && v.Ext != from {
		return []alarmTarget{{view: v, timeout: 60 * time.Second}}
	}
	return nil
}

func (s *Server) bridge(c *call, offer sdpInfo) {
	result := "no_answer"
	for i, t := range c.targets {
		if c.ctx.Err() != nil {
			c.finish("canceled")
			return
		}
		c.attempt = i
		if i > 0 {
			c.level = t.level
			c.stateMu.Lock()
			c.to = t.view.Ext
			c.stateMu.Unlock()
			if c.alarmID != "" {
				c.server.alarms.Update(c.alarmID, func(a *store.Alarm) {
					if a.State == "closed" {
						return
					}
					a.State = "ringing"
					a.Level = t.level
					a.LevelName = t.levelName
					a.To = t.view.Ext
				})
				c.server.emit("alarm.escalated", map[string]any{
					"alarm_id": c.alarmID, "call_id": c.id, "level": t.level,
					"level_name": t.levelName, "to": t.view.Ext,
					"device_name": t.view.Name, "zone": t.view.Zone,
				})
			}
			c.server.log.Info("call escalated", "call_id", c.id, "level", t.level, "to", t.view.Ext)
		}
		ok, res := c.tryTarget(t, offer)
		if ok {
			<-c.ctx.Done()
			c.finish("")
			return
		}
		result = res
		if c.ctx.Err() != nil {
			c.finish("canceled")
			return
		}
	}

	c.stateMu.RLock()
	lastCode, lastReason, lastError := c.lastCode, c.lastReason, c.lastError
	c.stateMu.RUnlock()
	code, reason := 480, "Temporarily Unavailable"
	if lastCode >= 300 {
		code, reason = lastCode, lastReason
	}
	if code == 401 || code == 407 {
		// The B-leg challenge is between MCS and the callee, not the caller.
		code, reason = 480, "Temporarily Unavailable"
	}
	if result == "busy" {
		code, reason = 486, "Busy Here"
	}
	if reason == "" {
		reason = "Temporarily Unavailable"
	}
	if c.ctx.Err() == nil {
		_ = c.a.Respond(code, reason, nil, c.aContactHeader())
	}
	s.log.Info("call rejected", "call_id", c.id, "from", c.from, "to", c.to, "result", result,
		"code", code, "reason", reason, "targets", len(c.targets),
		"b_leg_code", lastCode, "b_leg_reason", lastReason, "b_leg_error", lastError)
	c.finish(result)
}

func (c *call) tryTarget(t alarmTarget, offer sdpInfo) (bool, string) {
	s := c.server
	ra, err := newRelay()
	if err != nil {
		return c.localFailure(t, "rtp-relay-a", err)
	}
	s.attachCapture(ra)
	rb, err := newRelay()
	if err != nil {
		ra.close()
		return c.localFailure(t, "rtp-relay-b", err)
	}
	s.attachCapture(rb)
	rec, err := newRecorder(s.dataDir, c.id)
	if err != nil {
		ra.close()
		rb.close()
		return c.localFailure(t, "recorder", err)
	}
	codecA := codecFor(offer)
	audioPT := offer.PayloadType
	c.stateMu.Lock()
	c.relayA, c.relayB, c.rec = ra, rb, rec
	c.codecA, c.audioPT = codecA, audioPT
	c.stateMu.Unlock()
	ra.transcode = s.mediaTranscode
	rb.transcode = s.mediaTranscode
	aMediaIP := mediaIPForSource(mediaConnIP(offer.AudioConnIP, offer.ConnIP), c.a.InviteRequest.Source())
	s.log.Info("a-leg media", "call_id", c.id, "sdp_ip", offer.ConnIP, "peer_ip", aMediaIP, "port", offer.AudioPort)
	aRTCPIP := rtcpIPFor(offer.AudioRTCPIP, aMediaIP, c.a.InviteRequest.Source())
	ra.setPeerRTCPHost(aMediaIP, aRTCPIP, offer.AudioPort, offer.AudioRTCPPort, offer.AudioRTCPMux)
	ra.codec = codecA

	hasVideo := offer.HasVideo && offer.VideoPort > 0
	var va, vb *relay
	if hasVideo {
		va, err = newRelay()
		if err != nil {
			c.cleanupAttempt()
			return c.localFailure(t, "rtp-relay-video-a", err)
		}
		s.attachCapture(va)
		vb, err = newRelay()
		if err != nil {
			va.close()
			c.cleanupAttempt()
			return c.localFailure(t, "rtp-relay-video-b", err)
		}
		s.attachCapture(vb)
		c.stateMu.Lock()
		c.videoA, c.videoB = va, vb
		c.stateMu.Unlock()
	}
	videoPortB, videoRTCPPortB := 0, 0
	if hasVideo {
		videoPortB = vb.port()
		videoRTCPPortB = vb.rtcpPort()
	}

	secureAudio := offer.AudioSecure
	secureVideo := hasVideo && offer.VideoSecure
	var aAudioKey, bAudioKey, aVideoKey, bVideoKey *srtpKey
	if secureAudio {
		if !offer.AudioCrypto.OK {
			c.cleanupAttempt()
			return c.localFailure(t, "srtp-offer-audio", fmt.Errorf("SAVP audio without a=crypto"))
		}
		if aAudioKey, err = newSRTPKeyWithTag(offer.AudioCrypto.Suite, offer.AudioCrypto.Tag); err != nil {
			c.cleanupAttempt()
			return c.localFailure(t, "srtp-key-audio-a", err)
		}
		if bAudioKey, err = newSRTPKeyFor(offer.AudioCrypto.Suite); err != nil {
			c.cleanupAttempt()
			return c.localFailure(t, "srtp-key-audio-b", err)
		}
	}
	if secureVideo {
		if !offer.VideoCrypto.OK {
			c.cleanupAttempt()
			return c.localFailure(t, "srtp-offer-video", fmt.Errorf("SAVP video without a=crypto"))
		}
		if aVideoKey, err = newSRTPKeyWithTag(offer.VideoCrypto.Suite, offer.VideoCrypto.Tag); err != nil {
			c.cleanupAttempt()
			return c.localFailure(t, "srtp-key-video-a", err)
		}
		if bVideoKey, err = newSRTPKeyFor(offer.VideoCrypto.Suite); err != nil {
			c.cleanupAttempt()
			return c.localFailure(t, "srtp-key-video-b", err)
		}
	}
	audioCryptoB, videoCryptoB := "", ""
	if secureAudio {
		audioCryptoB = bAudioKey.SDP
	}
	if secureVideo {
		videoCryptoB = bVideoKey.SDP
	}
	sdpB, err := rewriteSDPWithCrypto(c.a.InviteRequest.Body(), rb.port(), rb.rtcpPort(), videoPortB, videoRTCPPortB, s.advertiseHost, audioCryptoB, videoCryptoB)
	if err != nil {
		c.cleanupAttempt()
		return c.localFailure(t, "sdp-rewrite", err)
	}
	uri, err := contactURIForView(t.view)
	if err != nil {
		c.cleanupAttempt()
		return c.localFailure(t, "contact-uri", err)
	}
	caller := c.from
	if caller == "" {
		caller = "anonymous"
	}
	bID := fmt.Sprintf("%s-b%d", c.id, c.attempt)
	c.stateMu.Lock()
	c.bCallID = bID
	c.stateMu.Unlock()
	s.log.Info("b-leg invite", "call_id", c.id, "to", t.view.Ext, "uri", uri.String(), "contact", t.view.Contact, "source", t.view.Source)
	reqB := sip.NewRequest(sip.INVITE, uri)
	reqB.AppendHeader(sip.NewHeader("From", fmt.Sprintf("<sip:%s@%s>;tag=%d", safeSIPValue(caller), safeSIPValue(s.domain), time.Now().UnixNano())))
	reqB.AppendHeader(sip.NewHeader("To", fmt.Sprintf("<sip:%s@%s>", safeSIPValue(t.view.Ext), safeSIPValue(s.domain))))
	reqB.AppendHeader(sip.NewHeader("Call-ID", bID))
	reqB.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	reqB.AppendHeader(sip.NewHeader("Max-Forwards", "69"))
	reqB.AppendHeader(s.contactForTransport(transportForView(t.view, uri)))
	reqB.AppendHeader(sip.NewHeader("User-Agent", serverName))
	reqB.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	reqB.SetBody(sdpB)

	timeout := t.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(c.ctx, timeout)
	defer cancel()

	dcs, err := s.dua.WriteInvite(ctx, reqB)
	if err != nil {
		res := c.failureResult(err, ctx)
		s.log.Info("b-leg invite failed", "call_id", c.id, "to", t.view.Ext, "result", res, "error", err)
		c.cleanupAttempt()
		return false, res
	}
	c.stateMu.Lock()
	c.b = dcs
	c.stateMu.Unlock()
	s.calls.addID(bID, c)

	err = dcs.WaitAnswer(ctx, sipgo.AnswerOptions{
		OnResponse: func(res *sip.Response) error {
			if res.StatusCode == 100 {
				return nil
			}
			s.log.Info("b-leg response", "call_id", c.id, "to", t.view.Ext, "code", res.StatusCode, "reason", res.Reason)
			if !res.IsProvisional() {
				c.stateMu.Lock()
				c.lastCode, c.lastReason = res.StatusCode, res.Reason
				c.stateMu.Unlock()
			}
			if res.IsProvisional() {
				body := res.Body()
				if len(body) > 0 {
					videoPortA, videoRTCPPortA := 0, 0
					if hasVideo {
						videoPortA = va.port()
						videoRTCPPortA = va.rtcpPort()
					}
					audioCryptoA, videoCryptoA := "", ""
					if aAudioKey != nil {
						audioCryptoA = aAudioKey.SDP
					}
					if aVideoKey != nil {
						videoCryptoA = aVideoKey.SDP
					}
					if rewritten, err := rewriteSDPWithCrypto(body, ra.port(), ra.rtcpPort(), videoPortA, videoRTCPPortA, s.advertiseHost, audioCryptoA, videoCryptoA); err == nil {
						body = rewritten
					}
				}
				if err := c.a.Respond(res.StatusCode, res.Reason, body, c.aContactHeader()); err != nil {
					if c.ctx.Err() == nil {
						s.log.Warn("forward provisional failed", "call_id", c.id, "error", err)
					}
					return err
				}
				return nil
			}
			return nil
		},
	})
	if err != nil {
		res := c.failureResult(err, ctx)
		s.log.Info("b-leg attempt failed", "call_id", c.id, "to", t.view.Ext, "result", res, "error", err)
		c.cleanupAttempt()
		return false, res
	}

	// RFC 3261 13.2.2.4: ACK every 2xx before doing anything else. If the
	// local SRTP/SDP checks below reject this target, we can then end the
	// confirmed dialog with BYE instead of leaving the callee retransmitting
	// its 200 response.
	ackCtx, ackCancel := context.WithTimeout(context.Background(), 3*time.Second)
	ackErr := dcs.Ack(ackCtx)
	ackCancel()
	if ackErr != nil {
		s.log.Warn("ack callee failed", "call_id", c.id, "to", t.view.Ext, "error", ackErr)
		c.cleanupAttempt()
		return false, "failed"
	}
	if c.ctx.Err() != nil {
		return c.failAnsweredTarget(dcs, "canceled")
	}

	answer := dcs.InviteResponse.Body()
	infoB := parseSDP(answer)
	if infoB.HasIPv6 || infoB.BadPayloadType || infoB.AudioLines > 1 || infoB.VideoLines > 1 {
		s.log.Warn("b-leg answer has unsupported media layout", "call_id", c.id,
			"ipv6", infoB.HasIPv6, "bad_pt", infoB.BadPayloadType, "audio_lines", infoB.AudioLines, "video_lines", infoB.VideoLines)
		return c.failAnsweredTarget(dcs, "failed")
	}
	if !infoB.HasAudio || infoB.AudioPort <= 0 {
		s.log.Warn("b-leg answer has no usable audio", "call_id", c.id, "to", t.view.Ext,
			"sdp_audio", infoB.HasAudio, "port", infoB.AudioPort)
		return c.failAnsweredTarget(dcs, "failed")
	}
	bMediaIP := mediaIPForSource(mediaConnIP(infoB.AudioConnIP, infoB.ConnIP), t.view.Source)
	if bMediaIP == "" {
		s.log.Warn("b-leg answer has no media address", "call_id", c.id, "to", t.view.Ext)
		return c.failAnsweredTarget(dcs, "failed")
	}
	s.log.Info("b-leg media", "call_id", c.id, "sdp_ip", infoB.ConnIP, "peer_ip", bMediaIP, "port", infoB.AudioPort)
	bRTCPIP := rtcpIPFor(infoB.AudioRTCPIP, bMediaIP, t.view.Source)
	rb.setPeerRTCPHost(bMediaIP, bRTCPIP, infoB.AudioPort, infoB.AudioRTCPPort, infoB.AudioRTCPMux)
	codecB := codecFor(infoB)
	// The answer forwarded to the caller is the B-leg answer, so the caller
	// actually sends codecB. Use it for the A-leg relay, recording and browser
	// attachments; codecA is only the offer-side value kept for the log.
	ra.codec = codecB
	rb.codec = codecB
	c.stateMu.Lock()
	c.codecB = codecB
	c.audioPT = infoB.PayloadType
	c.stateMu.Unlock()
	s.log.Info("call codecs", "call_id", c.id, "a_offer", codecA, "selected", codecB, "transcode", s.mediaTranscode)
	videoOK := hasVideo && infoB.HasVideo && infoB.VideoPort > 0
	videoPortA, videoRTCPPortA := 0, 0
	if videoOK {
		videoPortA = va.port()
		videoRTCPPortA = va.rtcpPort()
		s.log.Info("call video", "call_id", c.id, "a_pt", offer.VideoPT, "b_pt", infoB.VideoPT,
			"a_rtcp_mux", offer.VideoRTCPMux, "b_rtcp_mux", infoB.VideoRTCPMux)
		// The two SDP answers may use different dynamic H264 payload types.
		// Rewrite the RTP PT per leg; otherwise the receiver sees a PT it did
		// not negotiate and may drop or mis-decode the video.
		if infoB.VideoPT != 0 {
			va.setOutPT(infoB.VideoPT)
		}
		if offer.VideoPT != 0 {
			vb.setOutPT(offer.VideoPT)
		}
	} else if va != nil {
		va.close()
		vb.close()
		c.stateMu.Lock()
		c.videoA, c.videoB = nil, nil
		c.stateMu.Unlock()
	}
	if !secureAudio && infoB.AudioSecure {
		return c.failAnsweredTarget(dcs, "failed")
	}
	if secureAudio {
		if !infoB.AudioSecure || !infoB.AudioCrypto.OK {
			return c.failAnsweredTarget(dcs, "failed")
		}
		rbIn, err := parseSRTPKey(infoB.AudioCrypto)
		if err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		raIn, err := parseSRTPKey(offer.AudioCrypto)
		if err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if rb.rx, err = rbIn.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if rb.tx, err = bAudioKey.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if ra.rx, err = raIn.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if ra.tx, err = aAudioKey.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
	}
	if !secureVideo && videoOK && infoB.VideoSecure {
		return c.failAnsweredTarget(dcs, "failed")
	}
	if secureVideo && videoOK {
		if !infoB.VideoSecure || !infoB.VideoCrypto.OK {
			return c.failAnsweredTarget(dcs, "failed")
		}
		vbIn, err := parseSRTPKey(infoB.VideoCrypto)
		if err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		vaIn, err := parseSRTPKey(offer.VideoCrypto)
		if err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if vb.rx, err = vbIn.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if vb.tx, err = bVideoKey.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if va.rx, err = vaIn.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
		if va.tx, err = aVideoKey.context(); err != nil {
			return c.failAnsweredTarget(dcs, "failed")
		}
	}
	audioCryptoA, videoCryptoA := "", ""
	if secureAudio {
		audioCryptoA = aAudioKey.SDP
	}
	if secureVideo && videoOK {
		videoCryptoA = aVideoKey.SDP
	}
	sdpA, err := rewriteSDPWithCrypto(answer, ra.port(), ra.rtcpPort(), videoPortA, videoRTCPPortA, s.advertiseHost, audioCryptoA, videoCryptoA)
	if err != nil {
		return c.failAnsweredTarget(dcs, "failed")
	}

	var tap *mediaTap
	if videoOK {
		tap = newMediaTap()
	}
	answeredAt := time.Now()
	c.stateMu.Lock()
	c.to = t.view.Ext
	c.answerAt = answeredAt
	c.result = "answered"
	c.videoTap = tap
	c.stateMu.Unlock()
	audioTap := newMediaTap()
	c.stateMu.Lock()
	c.audioTap = audioTap
	c.stateMu.Unlock()
	ra.startWithTap(rb, func(payload []byte, pt uint8) { rec.writeA(payload, codecB) }, audioTap.push)
	rb.start(ra, func(payload []byte, pt uint8) { rec.writeB(payload, codecB) })
	if videoOK {
		aVideoIP := mediaIPForSource(mediaConnIP(offer.VideoConnIP, offer.ConnIP), c.a.InviteRequest.Source())
		bVideoIP := mediaIPForSource(mediaConnIP(infoB.VideoConnIP, infoB.ConnIP), t.view.Source)
		va.setPeerRTCPHost(aVideoIP, rtcpIPFor(offer.VideoRTCPIP, aVideoIP, c.a.InviteRequest.Source()), offer.VideoPort, offer.VideoRTCPPort, offer.VideoRTCPMux)
		vb.setPeerRTCPHost(bVideoIP, rtcpIPFor(infoB.VideoRTCPIP, bVideoIP, t.view.Source), infoB.VideoPort, infoB.VideoRTCPPort, infoB.VideoRTCPMux)
		va.startWithTap(vb, nil, tap.push)
		vb.start(va, nil)
	}

	// Respond with a transport-correct Contact (sips for a TLS caller).
	// RespondSDP waits for the caller's ACK; keep it off the media path.
	go func() {
		res := sip.NewSDPResponseFromRequest(c.a.InviteRequest, sdpA)
		res.AppendHeader(c.aContactHeader())
		if err := c.a.WriteResponse(res); err != nil && c.ctx.Err() == nil {
			s.log.Warn("answer/ack failed", "call_id", c.id, "error", err)
		}
	}()
	go c.watchAck()
	if c.alarmID != "" {
		s.alarms.Update(c.alarmID, func(a *store.Alarm) {
			if a.State == "closed" {
				return
			}
			a.State = "answered"
			a.AnsweredAt = answeredAt.Format(time.RFC3339)
			a.AnsweredBy = t.view.Ext
			a.To = t.view.Ext
		})
		s.emit("alarm.answered", map[string]any{
			"alarm_id": c.alarmID, "call_id": c.id, "answered_by": t.view.Ext,
			"ts": time.Now().Format(time.RFC3339),
		})
	}
	s.log.Info("call answered", "call_id", c.id, "from", c.from, "to", t.view.Ext)
	s.emit("call.answered", map[string]any{"call_id": c.id, "from": c.from, "to": t.view.Ext, "ts": time.Now().Format(time.RFC3339)})
	return true, "answered"
}

func (c *call) failureResult(err error, ctx context.Context) string {
	if c.ctx.Err() != nil {
		return "canceled"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "no_answer"
	}
	if err != nil {
		c.stateMu.Lock()
		c.lastError = err.Error()
		c.stateMu.Unlock()
	}
	var dialogErr *sipgo.ErrDialogResponse
	if errors.As(err, &dialogErr) && dialogErr.Res != nil {
		code, reason := dialogErr.Res.StatusCode, dialogErr.Res.Reason
		c.stateMu.Lock()
		c.lastCode, c.lastReason = code, reason
		c.stateMu.Unlock()
		switch code {
		case 486, 600:
			return "busy"
		case 408, 480:
			return "no_answer"
		case 603:
			return "rejected"
		}
	}
	return "failed"
}

// watchAck implements RFC 3261 13.3.1.4: if the caller does not ACK the 200
// within 64*T1, terminate the session instead of leaving both legs up forever.
func (c *call) watchAck() {
	timer := time.NewTimer(64 * sip.T1)
	defer timer.Stop()
	select {
	case <-c.ctx.Done():
		return
	case <-timer.C:
	}
	c.stateMu.RLock()
	ackAt := c.ackAt
	c.stateMu.RUnlock()
	if !ackAt.IsZero() {
		return
	}
	c.server.log.Warn("caller did not ACK 200, terminating", "call_id", c.id)
	c.hangup(true)
}

// failAnsweredTarget closes a B-leg dialog that already sent a 2xx response.
// The caller must ACK the 2xx first; per RFC 3261 section 15 the session is
// then terminated with BYE instead of leaving the callee retransmitting.
func (c *call) failAnsweredTarget(dcs *sipgo.DialogClientSession, result string) (bool, string) {
	// lastCode keeps the B-leg status for the CDR (200 here); bridge only
	// forwards 3xx-6xx, so this target still produces 480/488 for the caller.
	if dcs != nil && dcs.InviteResponse != nil && dcs.InviteResponse.IsSuccess() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := dcs.Bye(ctx); err != nil {
			c.server.log.Warn("b-leg bye failed", "call_id", c.id, "error", err)
		}
		cancel()
	}
	c.cleanupAttempt()
	return false, result
}

func (c *call) cleanupAttempt() {
	c.stateMu.Lock()
	b := c.b
	c.b = nil
	bID := c.bCallID
	c.bCallID = ""
	relayA, relayB, videoA, videoB := c.relayA, c.relayB, c.videoA, c.videoB
	c.relayA, c.relayB, c.videoA, c.videoB = nil, nil, nil, nil
	tap, audioTap, rec := c.videoTap, c.audioTap, c.rec
	c.videoTap, c.audioTap, c.rec = nil, nil, nil
	c.stateMu.Unlock()
	if b != nil {
		_ = b.Close()
	}
	if bID != "" {
		c.server.calls.removeID(bID)
	}
	if relayA != nil {
		relayA.close()
	}
	if relayB != nil {
		relayB.close()
	}
	if videoA != nil {
		videoA.close()
	}
	if videoB != nil {
		videoB.close()
	}
	if tap != nil {
		tap.close()
	}
	if audioTap != nil {
		audioTap.close()
	}
	if rec != nil {
		_ = rec.close()
	}
}

func (c *call) hangup(fromCaller bool) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		c.stateMu.RLock()
		b := c.b
		a := c.a
		c.stateMu.RUnlock()
		if fromCaller {
			if b != nil {
				_ = b.Bye(ctx)
			}
		} else if a != nil {
			_ = a.Bye(ctx)
		}
		c.finish("")
	}()
}

func (c *call) finish(result string) {
	c.once.Do(func() {
		c.stateMu.Lock()
		if result != "" && c.result != "answered" {
			c.result = result
		}
		if c.result == "" {
			c.result = "failed"
		}
		resultValue := c.result
		answeredAt := c.answerAt
		to := c.to
		relayA, relayB, videoA, videoB := c.relayA, c.relayB, c.videoA, c.videoB
		tap, audioTap, rec := c.videoTap, c.audioTap, c.rec
		c.relayA, c.relayB, c.videoA, c.videoB = nil, nil, nil, nil
		c.videoTap, c.audioTap, c.rec = nil, nil, nil
		c.stateMu.Unlock()
		var aRX, aTX, bRX, bTX uint64
		if relayA != nil {
			aRX, aTX = relayA.rxRTP.Load(), relayA.txRTP.Load()
		}
		if relayB != nil {
			bRX, bTX = relayB.rxRTP.Load(), relayB.txRTP.Load()
		}
		c.server.log.Info("rtp stats", "call_id", c.id, "a_rx", aRX, "a_tx", aTX, "b_rx", bRX, "b_tx", bTX)
		var vaRX, vaTX, vbRX, vbTX, vaErr, vbErr uint64
		if videoA != nil {
			vaRX, vaTX, vaErr = videoA.rxRTP.Load(), videoA.txRTP.Load(), videoA.txErr.Load()
		}
		if videoB != nil {
			vbRX, vbTX, vbErr = videoB.rxRTP.Load(), videoB.txRTP.Load(), videoB.txErr.Load()
		}
		if videoA != nil || videoB != nil {
			c.server.log.Info("video rtp stats", "call_id", c.id, "a_rx", vaRX, "a_tx", vaTX, "b_rx", vbRX, "b_tx", vbTX, "a_err", vaErr, "b_err", vbErr)
		}
		if relayA != nil {
			relayA.close()
		}
		if relayB != nil {
			relayB.close()
		}
		if videoA != nil {
			videoA.close()
		}
		if videoB != nil {
			videoB.close()
		}
		if tap != nil {
			tap.close()
		}
		if audioTap != nil {
			audioTap.close()
		}
		recording := ""
		if rec != nil {
			recording = rec.close()
		}
		end := time.Now()
		duration := 0
		if !answeredAt.IsZero() {
			duration = int(end.Sub(answeredAt).Seconds())
			if duration < 0 {
				duration = 0
			}
		}
		c.stateMu.RLock()
		lastCode, lastReason := c.lastCode, c.lastReason
		c.stateMu.RUnlock()
		cdr := store.CDR{
			ID:         c.id,
			CallID:     c.id,
			From:       c.from,
			To:         to,
			StartAt:    c.startAt.Format(time.RFC3339),
			EndAt:      end.Format(time.RFC3339),
			Duration:   duration,
			Result:     resultValue,
			BLegCode:   lastCode,
			BLegReason: lastReason,
			Recording:  recording,
		}
		if !answeredAt.IsZero() {
			cdr.AnswerAt = answeredAt.Format(time.RFC3339)
		}
		c.server.cdr.Add(cdr)
		c.server.emit("call.ended", cdr)
		if c.alarmID != "" {
			state := "unanswered"
			if resultValue == "answered" {
				state = "pending"
			}
			c.server.alarms.Update(c.alarmID, func(a *store.Alarm) {
				if a.State != "closed" {
					a.State = state
				}
				a.EndedAt = end.Format(time.RFC3339)
				a.Recording = recording
			})
			c.server.emit("alarm.updated", map[string]any{
				"alarm_id": c.alarmID, "call_id": c.id, "state": state,
				"result": resultValue, "recording": recording,
			})
		}
		c.server.calls.remove(c)
		c.cancel()
		c.server.log.Info("call ended", "call_id", c.id, "result", resultValue, "duration_s", duration, "recording", recording)
	})
}

func (s *Server) handleBye(req *sip.Request, tx sip.ServerTransaction) {
	id := req.CallID().Value()
	if p := s.conference.byCallID(id); p != nil {
		if p.dss == nil || !dialogMatchesUAS(req, p.dss.ID) {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
			return
		}
		if err := p.dss.ReadBye(req, tx); err != nil {
			s.respondByeError(req, tx, err)
			return
		}
		p.stop(false)
		return
	}
	if ps := s.pagingGet(id); ps != nil {
		if ps.dss == nil || !dialogMatchesUAS(req, ps.dss.ID) {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
			return
		}
		if err := ps.dss.ReadBye(req, tx); err != nil {
			s.respondByeError(req, tx, err)
			return
		}
		ps.stop()
		return
	}
	if s.bc != nil && s.bc.handleBye(req, tx) {
		return
	}
	c := s.calls.get(id)
	if c == nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	c.stateMu.RLock()
	a, b := c.a, c.b
	c.stateMu.RUnlock()

	// RFC 3261 12.2.2: the dialog is identified by Call-ID plus both tags.
	// A BYE with a stale CSeq is rejected with 500, not silently accepted.
	if a != nil {
		if dlgID, err := sip.DialogIDFromRequestUAS(req); err == nil && dlgID == a.ID {
			if err := a.ReadBye(req, tx); err != nil {
				s.respondByeError(req, tx, err)
				return
			}
			c.hangup(true)
			return
		}
	}
	if b != nil {
		if dlgID, err := sip.DialogIDFromRequestUAC(req); err == nil && dlgID == b.ID {
			if err := b.ReadBye(req, tx); err != nil {
				s.respondByeError(req, tx, err)
				return
			}
			c.hangup(false)
			return
		}
	}
	_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
}

func dialogMatchesUAS(req *sip.Request, id string) bool {
	got, err := sip.DialogIDFromRequestUAS(req)
	return err == nil && got == id
}

func (s *Server) respondByeError(req *sip.Request, tx sip.ServerTransaction, err error) {
	code, reason := 481, "Call/Transaction Does Not Exist"
	if errors.Is(err, sipgo.ErrDialogInvalidCseq) {
		code, reason = 500, "Server Internal Error"
	}
	s.log.Warn("bye rejected", "call_id", req.CallID().Value(), "code", code, "error", err)
	_ = tx.Respond(sip.NewResponseFromRequest(req, code, reason, nil))
}

func (s *Server) handleAck(req *sip.Request, tx sip.ServerTransaction) {
	id := req.CallID().Value()
	if p := s.conference.byCallID(id); p != nil {
		if p.dss == nil || !dialogMatchesUAS(req, p.dss.ID) {
			return // ACK is never answered; ignore a mismatched dialog.
		}
		if err := p.dss.ReadAck(req, tx); err != nil {
			s.log.Warn("conference ack", "call_id", id, "error", err)
		}
		return
	}
	if ps := s.pagingGet(id); ps != nil {
		if ps.dss == nil || !dialogMatchesUAS(req, ps.dss.ID) {
			return
		}
		if err := ps.dss.ReadAck(req, tx); err != nil {
			s.log.Warn("paging ack", "call_id", id, "error", err)
		}
		return
	}
	c := s.calls.get(id)
	if c == nil {
		return
	}
	c.stateMu.RLock()
	a := c.a
	c.stateMu.RUnlock()
	if a == nil {
		return
	}
	if got, err := sip.DialogIDFromRequestUAS(req); err == nil && got == a.ID {
		if err := a.ReadAck(req, tx); err != nil {
			s.log.Warn("ack from caller", "call_id", c.id, "error", err)
			return
		}
		c.stateMu.Lock()
		c.ackAt = time.Now()
		lateCh := c.lateAnswerCh
		c.stateMu.Unlock()
		if lateCh != nil {
			select {
			case lateCh <- append([]byte(nil), req.Body()...):
			default:
			}
		}
	}
}

// handleCancel is only invoked by sipgo when no INVITE server transaction
// matches the CANCEL. Per RFC 3261 section 9.2 that is a 481 response; a
// CANCEL for an already-established dialog must not tear it down. CANCELs
// that do match an in-progress INVITE are handled by the transaction layer,
// which sends 200 for the CANCEL and 487 for the INVITE.
func (s *Server) handleCancel(req *sip.Request, tx sip.ServerTransaction) {
	s.log.Info("unmatched cancel", "call_id", req.CallID().Value(), "source", req.Source())
	_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
}

func (s *Server) handleInfo(req *sip.Request, tx sip.ServerTransaction) {
	if !s.hasSIPDialog(req) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	if len(req.Body()) > 0 {
		ct := strings.ToLower(strings.TrimSpace(headerValue(req, "Content-Type")))
		if ct != "application/dtmf-relay" && ct != "application/dtmf" {
			res := sip.NewResponseFromRequest(req, 415, "Unsupported Media Type", nil)
			res.AppendHeader(sip.NewHeader("Accept", "application/dtmf-relay, application/dtmf"))
			res.AppendHeader(sip.NewHeader("Server", serverName))
			_ = tx.Respond(res)
			return
		}
	}
	_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
}

// CloseAlarm closes an alarm event and notifies subscribers.
func (s *Server) CloseAlarm(id, disposition, note string) (store.Alarm, bool) {
	if disposition == "" {
		disposition = "other"
	}
	a, ok := s.alarms.Update(id, func(a *store.Alarm) {
		a.State = "closed"
		a.ClosedAt = time.Now().Format(time.RFC3339)
		a.Disposition = disposition
		a.Note = note
	})
	if ok {
		s.emit("alarm.closed", a)
	}
	return a, ok
}

// UnlockCall sends an in-dialog DTMF INFO to the callee (door station).
func (s *Server) UnlockCall(ctx context.Context, callID, code string) error {
	c := s.calls.getByID(callID)
	if c == nil {
		return fmt.Errorf("call not found")
	}
	c.stateMu.RLock()
	answeredAt := c.answerAt
	to := c.to
	a := c.a
	b := c.b
	c.stateMu.RUnlock()
	if answeredAt.IsZero() {
		return fmt.Errorf("call is not answered")
	}
	if code == "" {
		code = "#"
	}
	var (
		uri  sip.Uri
		send func(context.Context, *sip.Request) (*sip.Response, error)
	)
	// Door station may be either leg: 6xxx caller (guard answers) or 6xxx callee.
	if strings.HasPrefix(c.from, "6") && a != nil {
		if cont := a.InviteRequest.Contact(); cont != nil {
			uri = cont.Address
		}
		send = a.Do
	} else if b != nil {
		uri = b.InviteRequest.Recipient
		if b.InviteResponse != nil {
			if cont := b.InviteResponse.Contact(); cont != nil {
				uri = cont.Address
			}
		}
		send = b.Do
	} else {
		return fmt.Errorf("no dialog for unlock")
	}
	req := sip.NewRequest(sip.INFO, uri)
	req.AppendHeader(sip.NewHeader("Content-Type", "application/dtmf-relay"))
	req.SetBody([]byte("Signal=" + code + "\r\nDuration=200\r\n"))
	res, err := send(ctx, req)
	if err != nil {
		return fmt.Errorf("dtmf-relay: %w", err)
	}
	if res.StatusCode != 200 {
		// Some door stations only accept the plain application/dtmf body.
		req2 := sip.NewRequest(sip.INFO, uri)
		req2.AppendHeader(sip.NewHeader("Content-Type", "application/dtmf"))
		req2.SetBody([]byte(code))
		res2, err2 := send(ctx, req2)
		if err2 != nil {
			return fmt.Errorf("dtmf info: %w", err2)
		}
		if res2.StatusCode != 200 {
			return fmt.Errorf("unlock rejected: %d %s", res2.StatusCode, res2.Reason)
		}
	}
	s.log.Info("unlock sent", "call_id", callID, "to", to, "code", code)
	s.emit("intercom.unlock", map[string]any{"call_id": callID, "to": to, "code": code, "result": "ok"})
	return nil
}

// EmitTestAlarm publishes a simulated alarm for console/demo testing.
func (s *Server) EmitTestAlarm(from, to string) {
	if from == "" {
		from = "1002"
	}
	if to == "" {
		to = "1001"
	}
	ev := s.alarms.Create(store.Alarm{
		From: from, To: to, AlarmNumber: "8000", DeviceName: "测试报警柱",
		Zone: "测试区", State: "ringing", Level: 0, LevelName: "测试", Test: true,
	})
	s.emit("alarm.created", map[string]any{
		"alarm_id": ev.ID, "call_id": "test-" + ev.ID, "from": from, "to": to,
		"alarm_number": "8000", "device_name": "测试报警柱", "zone": "测试区",
		"started_at": ev.StartedAt, "test": true,
	})
}

func (s *Server) ActiveCalls() []CallView {
	calls := s.calls.list()
	out := make([]CallView, 0, len(calls))
	for _, c := range calls {
		c.stateMu.RLock()
		state := "ringing"
		if !c.answerAt.IsZero() {
			state = "answered"
		}
		to := c.to
		video := c.videoTap != nil
		alarm := c.alarmID != ""
		c.stateMu.RUnlock()
		out = append(out, CallView{
			CallID:    c.id,
			From:      c.from,
			To:        to,
			State:     state,
			StartedAt: c.startAt.Format(time.RFC3339),
			Video:     video,
			Alarm:     alarm,
		})
	}
	return out
}

func contactURI(raw string) (sip.Uri, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return sip.Uri{}, fmt.Errorf("empty contact")
	}
	if i := strings.Index(s, "<"); i >= 0 {
		if j := strings.Index(s[i:], ">"); j > 0 {
			s = s[i+1 : i+j]
		}
	}
	var u sip.Uri
	if err := sip.ParseUri(s, &u); err != nil {
		return sip.Uri{}, err
	}
	return u, nil
}

// contactURIForView routes to the REGISTER source when the Contact points at
// a loopback/benchmark address (common with Windows VPN/TUN adapters). This is
// the SIP equivalent of latching; the real source IP is where the client is.
func contactURIForView(v store.View) (sip.Uri, error) {
	uri, err := contactURI(v.Contact)
	if err != nil {
		return sip.Uri{}, err
	}
	if v.Transport != "" {
		if _, ok := uri.UriParams.Get("transport"); !ok {
			uri.UriParams.Add("transport", v.Transport)
		}
	}
	ip := net.ParseIP(uri.Host)
	if ip == nil {
		return uri, nil
	}
	bad := ip.IsUnspecified()
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
		bad = true // 198.18.0.0/15, commonly used by VPN fake-IP
	}
	host, port, err := splitHostPort(v.Source)
	if err != nil || host == "" {
		return uri, nil
	}
	if ip.IsLoopback() {
		// Local tests register a loopback Contact from an ephemeral source port;
		// keep the Contact unless the source is a real non-loopback interface.
		if srcIP := net.ParseIP(host); srcIP != nil && srcIP.IsLoopback() {
			return uri, nil
		}
		bad = true
	}
	if !bad {
		return uri, nil
	}
	uri.Host = host
	if port > 0 {
		uri.Port = port
	}
	return uri, nil
}

// mediaIPForSource replaces a loopback/benchmark SDP connection address with
// the real signaling source (same problem as fake-IP Contact headers).
func mediaIPForSource(sdpIP, source string) string {
	ip := net.ParseIP(sdpIP)
	if ip == nil {
		return sdpIP
	}
	bad := ip.IsUnspecified()
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
		bad = true
	}
	host, _, err := splitHostPort(source)
	if err != nil || host == "" {
		return sdpIP
	}
	if ip.IsLoopback() {
		if srcIP := net.ParseIP(host); srcIP != nil && srcIP.IsLoopback() {
			return sdpIP
		}
		bad = true
	}
	if !bad {
		return sdpIP
	}
	return host
}

func mediaConnIP(mediaIP, sessionIP string) string {
	if mediaIP != "" {
		return mediaIP
	}
	return sessionIP
}

func rtcpIPFor(sdpRTCPIP, mediaIP, source string) string {
	if sdpRTCPIP == "" {
		return mediaIP
	}
	return mediaIPForSource(sdpRTCPIP, source)
}

func codecFor(info sdpInfo) string {
	if info.Codec != "" {
		return info.Codec
	}
	if info.PayloadType == 8 {
		return "PCMA"
	}
	return "PCMU"
}

func (s *Server) checkSRTPPolicy(offer sdpInfo) error {
	switch s.srtpMode {
	case "required":
		if !offer.AudioSecure || !offer.AudioCrypto.OK || !supportedSRTPSuite(offer.AudioCrypto.Suite) {
			return fmt.Errorf("SRTP Required")
		}
		if offer.HasVideo && offer.VideoPort > 0 && (!offer.VideoSecure || !offer.VideoCrypto.OK || !supportedSRTPSuite(offer.VideoCrypto.Suite)) {
			return fmt.Errorf("SRTP Required")
		}
	case "off":
		if offer.AudioSecure || (offer.HasVideo && offer.VideoPort > 0 && offer.VideoSecure) {
			return fmt.Errorf("SRTP Disabled")
		}
	default:
		// auto/secure offer: do not let an unsupported suite through and then
		// fail after the B-leg has already sent 200.
		if offer.AudioSecure && (!offer.AudioCrypto.OK || !supportedSRTPSuite(offer.AudioCrypto.Suite)) {
			return fmt.Errorf("SRTP Not Supported")
		}
		if offer.HasVideo && offer.VideoPort > 0 && offer.VideoSecure && (!offer.VideoCrypto.OK || !supportedSRTPSuite(offer.VideoCrypto.Suite)) {
			return fmt.Errorf("SRTP Not Supported")
		}
	}
	return nil
}

func (c *call) aContactHeader() *sip.ContactHeader {
	tp := ""
	if c.a != nil && c.a.InviteRequest != nil {
		tp = c.a.InviteRequest.Transport()
	}
	return c.server.contactForTransport(tp)
}

func (c *call) localFailure(t alarmTarget, stage string, err error) (bool, string) {
	msg := stage
	if err != nil {
		msg += ": " + err.Error()
	}
	c.stateMu.Lock()
	c.lastError = msg
	c.stateMu.Unlock()
	c.server.log.Warn("b-leg prepare failed", "call_id", c.id, "to", t.view.Ext, "stage", stage, "error", err)
	return false, "failed"
}
