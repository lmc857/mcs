package sipserver

import (
	"context"
	"fmt"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"mcs/internal/store"
)

// lateOfferSDP is the UAS offer used when the caller INVITEs without SDP.
// The caller answers this offer in its ACK; MCS then uses that answer for the
// A-leg and an equivalent offer for the B-leg.
func lateOfferSDP(host string, rtpPort, rtcpPort int) []byte {
	return []byte(fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 %s\r\ns=MCS Late Offer\r\nc=IN IP4 %s\r\nt=0 0\r\n"+
		"m=audio %d RTP/AVP 0\r\na=rtcp:%d IN IP4 %s\r\na=rtpmap:0 PCMU/8000\r\na=sendrecv\r\n",
		host, host, rtpPort, rtcpPort, host))
}

// handleLateOfferInvite implements the offerless INVITE (late offer) flow:
// 200 carries MCS's offer, the caller's ACK carries the answer, and only then
// is the call connected to the B-leg.
func (s *Server) handleLateOfferInvite(req *sip.Request, tx sip.ServerTransaction, from, to string, targets []alarmTarget) {
	dss, err := s.dua.ReadInvite(req, tx)
	if err != nil {
		s.log.Warn("read late-offer invite", "error", err, "from", from)
		s.respond(req, tx, 400, "Bad Request")
		return
	}
	copyInviteToTag(req, dss)
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	c := &call{
		id:           fmt.Sprintf("mcs-%d-%d", now.UnixNano(), callSeq.Add(1)),
		aCallID:      dss.InviteRequest.CallID().Value(),
		from:         from,
		to:           targets[0].view.Ext,
		a:            dss,
		startAt:      now,
		targets:      targets,
		ctx:          ctx,
		cancel:       cancel,
		server:       s,
		lateAnswerCh: make(chan []byte, 1),
	}
	s.calls.add(c)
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
	s.log.Info("late-offer call incoming", "call_id", c.id, "from", from, "to", c.to, "source", req.Source())
	s.emit("call.incoming", CallView{CallID: c.id, From: from, To: c.to, State: "ringing", StartedAt: now.Format(time.RFC3339)})
	_ = dss.Respond(100, "Trying", nil)
	s.lateOfferBridge(c, targets[0])
}

func (s *Server) lateOfferBridge(c *call, t alarmTarget) {
	ra, err := newRelay()
	if err != nil {
		s.lateFail(c, nil, "failed")
		return
	}
	s.attachCapture(ra)
	rb, err := newRelay()
	if err != nil {
		ra.close()
		s.lateFail(c, nil, "failed")
		return
	}
	s.attachCapture(rb)
	rec, err := newRecorder(s.dataDir, c.id)
	if err != nil {
		ra.close()
		rb.close()
		s.lateFail(c, nil, "failed")
		return
	}
	ra.transcode, rb.transcode = s.mediaTranscode, s.mediaTranscode
	c.stateMu.Lock()
	c.relayA, c.relayB, c.rec = ra, rb, rec
	c.stateMu.Unlock()

	// Offer to the caller. WriteResponse blocks until the ACK, which carries
	// the answer, so keep it off the B-leg path.
	offerA := lateOfferSDP(s.advertiseHost, ra.port(), ra.rtcpPort())
	go func() {
		res := sip.NewSDPResponseFromRequest(c.a.InviteRequest, offerA)
		res.AppendHeader(c.aContactHeader())
		if err := c.a.WriteResponse(res); err != nil && c.ctx.Err() == nil {
			s.log.Warn("late-offer answer/ack failed", "call_id", c.id, "error", err)
		}
	}()

	uri, err := contactURIForView(t.view)
	if err != nil {
		s.lateFail(c, nil, "failed")
		return
	}
	offerB := lateOfferSDP(s.advertiseHost, rb.port(), rb.rtcpPort())
	bID := fmt.Sprintf("%s-b0", c.id)
	reqB := sip.NewRequest(sip.INVITE, uri)
	reqB.AppendHeader(sip.NewHeader("From", fmt.Sprintf("<sip:%s@%s>;tag=%d", safeSIPValue(c.from), safeSIPValue(s.domain), time.Now().UnixNano())))
	reqB.AppendHeader(sip.NewHeader("To", fmt.Sprintf("<sip:%s@%s>", safeSIPValue(t.view.Ext), safeSIPValue(s.domain))))
	reqB.AppendHeader(sip.NewHeader("Call-ID", bID))
	reqB.AppendHeader(sip.NewHeader("CSeq", "1 INVITE"))
	reqB.AppendHeader(sip.NewHeader("Max-Forwards", "69"))
	reqB.AppendHeader(s.contactForTransport(transportForView(t.view, uri)))
	reqB.AppendHeader(sip.NewHeader("User-Agent", serverName))
	reqB.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	reqB.SetBody(offerB)

	timeout := t.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	bctx, bcancel := context.WithTimeout(c.ctx, timeout)
	defer bcancel()
	dcs, err := s.dua.WriteInvite(bctx, reqB)
	if err != nil {
		s.lateFail(c, nil, "failed")
		return
	}
	c.stateMu.Lock()
	c.b = dcs
	c.bCallID = bID
	c.stateMu.Unlock()
	s.calls.addID(bID, c)
	if err := dcs.WaitAnswer(bctx, sipgo.AnswerOptions{}); err != nil {
		s.log.Info("late-offer b-leg failed", "call_id", c.id, "error", err)
		s.lateFail(c, dcs, "failed")
		return
	}
	ackCtx, ackCancel := context.WithTimeout(context.Background(), 3*time.Second)
	ackErr := dcs.Ack(ackCtx)
	ackCancel()
	if ackErr != nil {
		s.lateFail(c, dcs, "failed")
		return
	}
	infoB := parseSDP(dcs.InviteResponse.Body())
	if !infoB.HasAudio || infoB.AudioPort <= 0 || infoB.HasIPv6 || infoB.AudioSecure ||
		infoB.BadPayloadType || infoB.AudioLines > 1 {
		s.lateFail(c, dcs, "failed")
		return
	}
	codecB := codecFor(infoB)
	bMediaIP := mediaIPForSource(mediaConnIP(infoB.AudioConnIP, infoB.ConnIP), t.view.Source)
	if bMediaIP == "" {
		s.lateFail(c, dcs, "failed")
		return
	}
	rb.codec = codecB
	bRTCPIP := rtcpIPFor(infoB.AudioRTCPIP, bMediaIP, t.view.Source)
	rb.setPeerRTCPHost(bMediaIP, bRTCPIP, infoB.AudioPort, infoB.AudioRTCPPort, infoB.AudioRTCPMux)

	var answer []byte
	select {
	case answer = <-c.lateAnswerCh:
	case <-time.After(10 * time.Second):
		s.log.Warn("late-offer ACK answer timeout", "call_id", c.id)
		s.lateFail(c, dcs, "failed")
		return
	case <-c.ctx.Done():
		s.lateFail(c, dcs, "canceled")
		return
	}
	infoA := parseSDP(answer)
	if !infoA.HasAudio || infoA.AudioPort <= 0 || infoA.HasIPv6 || infoA.AudioSecure ||
		infoA.BadPayloadType || infoA.AudioLines > 1 || infoA.VideoPort > 0 {
		s.log.Warn("late-offer invalid ACK answer", "call_id", c.id, "sdp_audio", infoA.HasAudio, "port", infoA.AudioPort)
		s.lateFail(c, dcs, "failed")
		return
	}
	codecA := codecFor(infoA)
	aMediaIP := mediaIPForSource(mediaConnIP(infoA.AudioConnIP, infoA.ConnIP), c.a.InviteRequest.Source())
	if aMediaIP == "" {
		s.lateFail(c, dcs, "failed")
		return
	}
	ra.codec = codecA
	aRTCPIP := rtcpIPFor(infoA.AudioRTCPIP, aMediaIP, c.a.InviteRequest.Source())
	ra.setPeerRTCPHost(aMediaIP, aRTCPIP, infoA.AudioPort, infoA.AudioRTCPPort, infoA.AudioRTCPMux)

	answerAt := time.Now()
	audioTap := newMediaTap()
	c.stateMu.Lock()
	c.answerAt = answerAt
	c.result = "answered"
	c.codecA, c.codecB = codecA, codecB
	c.audioPT = infoA.PayloadType
	c.audioTap = audioTap
	c.stateMu.Unlock()
	ra.startWithTap(rb, func(payload []byte, pt uint8) { rec.writeA(payload, codecA) }, audioTap.push)
	rb.start(ra, func(payload []byte, pt uint8) { rec.writeB(payload, codecB) })

	if c.alarmID != "" {
		s.alarms.Update(c.alarmID, func(a *store.Alarm) {
			if a.State == "closed" {
				return
			}
			a.State = "answered"
			a.AnsweredAt = answerAt.Format(time.RFC3339)
			a.AnsweredBy = t.view.Ext
			a.To = t.view.Ext
		})
		s.emit("alarm.answered", map[string]any{
			"alarm_id": c.alarmID, "call_id": c.id, "answered_by": t.view.Ext,
			"ts": time.Now().Format(time.RFC3339),
		})
	}
	s.log.Info("late-offer call answered", "call_id", c.id, "from", c.from, "to", t.view.Ext, "a_codec", codecA, "b_codec", codecB)
	s.emit("call.answered", map[string]any{"call_id": c.id, "from": c.from, "to": t.view.Ext, "ts": time.Now().Format(time.RFC3339)})

	<-c.ctx.Done()
	c.finish("")
}

func (s *Server) lateFail(c *call, b *sipgo.DialogClientSession, result string) {
	if b != nil && b.InviteResponse != nil && b.InviteResponse.IsSuccess() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = b.Bye(ctx)
		cancel()
	}
	c.stateMu.RLock()
	a := c.a
	c.stateMu.RUnlock()
	if a != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = a.Bye(ctx)
		cancel()
	}
	c.finish(result)
}
