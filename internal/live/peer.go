package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

func videoCodec(codec string) webrtc.RTPCodecCapability {
	c := webrtc.RTPCodecCapability{MimeType: "video/" + codec, ClockRate: 90000, RTCPFeedback: []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}}}
	if codec == H264 {
		// TS6's InternalDecoderFactory only accepts Constrained High (640c1f/640c29).
		c.SDPFmtpLine = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f"
	}
	return c
}

var opus = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1;stereo=1"}

type DebugLog func(string)

func (log DebugLog) printf(format string, args ...any) {
	if log != nil {
		log(fmt.Sprintf(format, args...))
	}
}

func (log DebugLog) failure(stage string, err error) {
	if log == nil || err == nil || errors.Is(err, context.Canceled) {
		return
	}
	log.printf("%s %T: %v", stage, err, err)
}

func (log DebugLog) peer(id stream.ID, client ts.ClientID) DebugLog {
	if log == nil {
		return nil
	}
	prefix := fmt.Sprintf("stream=%s client=%d ", id, client)
	return func(message string) { log(prefix + message) }
}

func (log DebugLog) Write(p []byte) (int, error) {
	log.printf("%s", strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

func (log DebugLog) connection(codecs []string) (*webrtc.PeerConnection, error) {
	var engine webrtc.MediaEngine
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	pt := webrtc.PayloadType(96)
	register := func(capability webrtc.RTPCodecCapability) error {
		if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: capability, PayloadType: pt}, webrtc.RTPCodecTypeVideo); err != nil {
			return err
		}
		rtx := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: 90000, SDPFmtpLine: fmt.Sprintf("apt=%d", pt)}
		err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: rtx, PayloadType: pt + 1}, webrtc.RTPCodecTypeVideo)
		pt += 2
		return err
	}
	for _, codec := range codecs {
		capability := videoCodec(codec)
		if codec == VP9 {
			capability.SDPFmtpLine = "profile-id=0"
			if err := register(capability); err != nil {
				return nil, err
			}
			capability.SDPFmtpLine = "profile-id=2"
		}
		if err := register(capability); err != nil {
			return nil, err
		}
	}
	var settings webrtc.SettingEngine
	if log != nil {
		settings.LoggerFactory = &logging.DefaultLoggerFactory{DefaultLogLevel: logging.LogLevelWarn, Writer: log}
	}
	// Gather in parallel across different routes and UDP ports on split networks.
	stunURLs := []string{
		"stun:stun.hitv.com:3478",
		"stun:stun.l.google.com:19302",
		"stun:stun.nextcloud.com:443",
	}
	cfg := webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: stunURLs}}}
	log.printf("WebRTC codecs=%v ICE servers=%+v", codecs, cfg.ICEServers)
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&engine), webrtc.WithSettingEngine(settings)).NewPeerConnection(cfg)
	if err == nil && log != nil {
		pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) { log.printf("ICE state=%s", state) })
		pc.SCTP().Transport().ICETransport().OnSelectedCandidatePairChange(func(pair *webrtc.ICECandidatePair) { log.printf("ICE selected %s", pair) })
	}
	return pc, err
}

// The TS peer exists only after Accept/Answer. Hold local candidates until
// then, and remote candidates until the corresponding SDP has arrived.
func (log DebugLog) gather(ctx context.Context, pc *webrtc.PeerConnection) <-chan stream.IceCandidate {
	out := make(chan stream.IceCandidate, 32)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			log.printf("ICE gathering complete")
			return
		}
		v := c.ToJSON()
		select {
		case out <- stream.IceCandidate{Candidate: v.Candidate, SDPMid: v.SDPMid, SDPMLineIndex: v.SDPMLineIndex}:
		case <-ctx.Done():
		}
	})
	return out
}

func (log DebugLog) candidate(direction string, c stream.IceCandidate) {
	if log == nil {
		return
	}
	raw, _ := json.Marshal(webrtc.ICECandidateInit{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex})
	log.printf("%s ICE %s", direction, raw)
}

func (m *Manager) signal(log DebugLog, ctx context.Context, pc *webrtc.PeerConnection, peer *stream.Peer, local <-chan stream.IceCandidate) error {
	m.activePeers.Add(1)
	defer m.activePeers.Add(-1)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	observe := func(s webrtc.PeerConnectionState) {
		log.printf("WebRTC state=%s", s)
		switch s {
		case webrtc.PeerConnectionStateConnected:
			deadline.Stop()
			for _, sender := range pc.GetSenders() {
				if video, ok := sender.Track().(*peerVideo); ok {
					video.requestKeyframe(video.trackIndex())
				}
			}
		case webrtc.PeerConnectionStateFailed:
			cancel(ErrP2pFailed)
		}
	}
	pc.OnConnectionStateChange(observe)
	observe(pc.ConnectionState())
	peer.OnClosed(func(ev stream.PeerClosedEvent) {
		log.printf("peer closed: %+v", ev)
		cancel(context.Canceled)
	})
	peer.OnSignal(func(raw stream.RawSignal) { log.printf("recv signal %s", raw.JSON) })
	var mu sync.Mutex
	var pending []webrtc.ICECandidateInit
	peer.OnAnswer(func(sdp string) {
		log.printf("recv SDP answer\n%s", sdp)
		mu.Lock()
		defer mu.Unlock()
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
			cancel(err)
			return
		}
		for _, c := range pending {
			if err := pc.AddICECandidate(c); err != nil {
				cancel(err)
				return
			}
		}
		pending = nil
	})
	peer.OnCandidate(func(c stream.IceCandidate) {
		log.candidate("recv", c)
		mu.Lock()
		defer mu.Unlock()
		v := webrtc.ICECandidateInit{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex}
		if pc.RemoteDescription() == nil {
			if len(pending) < 128 {
				pending = append(pending, v)
			} else {
				log.printf("ICE candidate dropped: still waiting for SDP")
			}
			return
		}
		if err := pc.AddICECandidate(v); err != nil {
			cancel(err)
		}
	})
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-deadline.C:
			if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
				log.printf("timeout after 30s: signaling=%s gathering=%s ice=%s peer=%s", pc.SignalingState(), pc.ICEGatheringState(), pc.ICEConnectionState(), pc.ConnectionState())
				if pc.RemoteDescription() == nil {
					return ErrSdpTimeout
				}
				return ErrP2pTimeout
			}
		case c := <-local:
			log.candidate("send", c)
			if err := peer.SendCandidate(ctx, c, stream.SignalOptions{}); err != nil {
				if cause := context.Cause(ctx); cause != nil {
					return cause
				}
				return err
			}
		}
	}
}

func (log DebugLog) closePeer(p *stream.Peer) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	log.failure("peer.Close", p.Close(ctx))
}

func (log DebugLog) readFeedback(sender *webrtc.RTPSender) {
	var lastReport time.Time
	var lastFrames uint64
	track := sender.Track()
	video, _ := track.(*peerVideo)
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil {
			if video != nil {
				video.feedbackClosed.Store(true)
			}
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, net.ErrClosed) {
				log.failure("read RTCP", err)
			}
			return
		}
		for _, packet := range packets {
			switch feedback := packet.(type) {
			case *rtcp.ReceiverReport:
				if video != nil {
					for _, r := range feedback.Reports {
						if r.SSRC == video.ssrc.Load() {
							video.report.Store(&videoReport{r, time.Now()})
							break
						}
					}
				}
				if log == nil || len(feedback.Reports) == 0 || time.Since(lastReport) < 5*time.Second {
					continue
				}
				now := time.Now()
				detail := ""
				if video != nil {
					idx := video.trackIndex()
					frames := video.frames[idx].Load()
					if !lastReport.IsZero() {
						seconds := now.Sub(lastReport).Seconds()
						detail = fmt.Sprintf(" %s=%.1ffps", video.codecs[idx], float64(frames-lastFrames)/seconds)
					}
					lastFrames = frames
					ice := sender.Transport().ICETransport()
					if stats, ok := ice.GetSelectedCandidatePairStats(); ok && stats.CurrentRoundTripTime > 0 {
						detail += fmt.Sprintf(" iceRTT=%.2fms", stats.CurrentRoundTripTime*1000)
					}
					detail += fmt.Sprintf(" remoteJitter=%.2fms", float64(feedback.Reports[0].Jitter)/90)
				}
				log.printf("%s RTCP receiver report%s: %+v", track.Kind(), detail, feedback.Reports)
				lastReport = now
			case *rtcp.TransportLayerNack:
				if video != nil {
					video.nack.Add(1)
				}
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if video != nil {
					if _, ok := packet.(*rtcp.PictureLossIndication); ok {
						video.pli.Add(1)
					} else {
						video.fir.Add(1)
					}
					video.requestKeyframe(video.trackIndex())
				}
			}
		}
	}
}

func (log DebugLog) offer(pc *webrtc.PeerConnection, video *peerVideo, audio *webrtc.TrackLocalStaticRTP) (webrtc.SessionDescription, error) {
	for _, track := range []webrtc.TrackLocal{video, audio} {
		tr, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
		if err != nil {
			return webrtc.SessionDescription{}, err
		}
		go log.readFeedback(tr.Sender())
	}
	return pc.CreateOffer(nil)
}

func (m *Manager) serve(log DebugLog, ctx context.Context, req *stream.JoinRequest, video *peerVideo, audio *webrtc.TrackLocalStaticRTP, refreshViewer func(*rtcPeer)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pc, err := log.connection(video.codecs)
	if err != nil {
		return err
	}
	defer func() { _ = pc.Close() }()
	local := log.gather(ctx, pc)
	offer, err := log.offer(pc, video, audio)
	if err != nil {
		return err
	}
	if err = pc.SetLocalDescription(offer); err != nil {
		return err
	}
	log.printf("send SDP offer\n%s", offer.SDP)
	peer, err := req.Accept(ctx, offer.SDP, stream.AcceptOptions{})
	if err != nil {
		return err
	}
	log.printf("offer accepted by server")
	rtc := &rtcPeer{peer.Peer, pc, video}
	refreshViewer(rtc)
	defer refreshViewer(rtc)
	defer log.closePeer(peer.Peer)
	return m.signal(log, ctx, pc, peer.Peer, local)
}

type Playback interface {
	PlayStream(id uint64, seq uint16, arrival int64, gain float64, data []byte) error
	EndStream(id uint64)
}

func (d *Session) Watch(ctx context.Context, s *stream.Streams, info stream.Info, settings Settings, audio Playback) (result error) {
	log := d.Debug.peer(info.ID, info.ClientID)
	defer func() {
		d.pending.Store(nil)
		log.failure("watch", result)
	}()
	opts, err := d.manager.ProbeContext(ctx, settings.SoftwareOnly)
	if err != nil {
		return err
	}
	var codecs []string
	decoders := map[string][]string{}
	for i, c := range ReceiveCodecs {
		if len(opts[i].Decoders) > 0 {
			codecs = append(codecs, c)
			decoders[c] = prefer(opts[i].Decoders, settings.Backends[i].Decoder)
		}
	}
	if len(codecs) == 0 {
		for _, o := range opts {
			if o.DecoderErr != nil {
				return o.DecoderErr
			}
		}
		return ErrNoDecoder
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pc, err := log.connection(codecs)
	if err != nil {
		return err
	}
	defer func() { _ = pc.Close() }()
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		log.printf("recv RTP codec=%s payload=%d ssrc=%d", track.Codec().MimeType, track.PayloadType(), track.SSRC())
		if track.Kind() == webrtc.RTPCodecTypeAudio {
			if audio == nil {
				return
			}
			id := 1<<32 | uint64(track.SSRC())
			defer audio.EndStream(id)
			start := time.Now()
			for {
				pkt, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				if err = audio.PlayStream(id, pkt.SequenceNumber, time.Since(start).Microseconds(), float64(d.Volume.Load())/100, pkt.Payload); err != nil {
					cancel(err)
					return
				}
			}
		}
		codec := strings.ToUpper(strings.TrimPrefix(track.Codec().MimeType, "video/"))
		if err := d.receive(ctx, pc, track, codec, decoders[codec]); err != nil {
			cancel(err)
			_ = pc.Close()
		}
	})
	log.printf("request watch")
	view, err := s.Watch(ctx, info.ID, stream.WatchOptions{ClientID: info.ClientID})
	if err != nil {
		return err
	}
	defer log.closePeer(view.Peer)
	rtc := &rtcPeer{view.Peer, pc, nil}
	d.rtc.add(rtc)
	defer d.rtc.remove(rtc)
	local := log.gather(ctx, pc)
	answer := func(offer string) error {
		log.printf("recv SDP offer\n%s", offer)
		sdp, err := answerOffer(pc, offer)
		if err != nil {
			return err
		}
		log.printf("send SDP answer\n%s", sdp)
		err = view.Answer(ctx, sdp, stream.SignalOptions{})
		if err == nil {
			log.printf("SDP answer sent")
		}
		return err
	}
	if err := answer(view.Offer()); err != nil {
		return err
	}
	view.OnOffer(func(offer string) {
		if err := answer(offer); err != nil {
			cancel(err)
		}
	})
	return d.manager.signal(log, ctx, pc, view.Peer, local)
}

func answerOffer(pc *webrtc.PeerConnection, offer string) (string, error) {
	remote := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}
	if err := pc.SetRemoteDescription(remote); err != nil {
		return "", err
	}
	desc, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	request, err := remote.Unmarshal()
	if err != nil {
		return "", err
	}
	reply, err := desc.Unmarshal()
	if err != nil {
		return "", err
	}
	hasVideo := false
	for _, media := range reply.MediaDescriptions {
		if media.MediaName.Media == "video" && media.MediaName.Port.Value != 0 {
			hasVideo = true
			break
		}
	}
	if !hasVideo {
		return "", ErrNoCompatibleVideo
	}
	if err := pc.SetLocalDescription(desc); err != nil {
		return "", err
	}

	// TS6 matches answers by the offer's o= version. Keep Pion's original
	// local description and echo the version only in the outgoing answer.
	reply.Origin.SessionVersion = request.Origin.SessionVersion
	wire, err := reply.Marshal()
	return string(wire), err
}

func (d *Session) receive(ctx context.Context, pc *webrtc.PeerConnection, track *webrtc.TrackRemote, codec string, decoders []string) error {
	defer d.pending.Store(nil)
	video := &inboundVideo{ssrc: track.SSRC(), codec: codec}
	d.inbound.Store(video)
	defer d.inbound.CompareAndSwap(video, nil)
	if len(decoders) == 0 {
		return &CodecError{Codec: codec, Decoder: true}
	}

	wp, err := d.manager.spawnWorker(nil, "watch-"+codec)
	if err != nil {
		return err
	}
	defer wp.close()

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	stopWorker := context.AfterFunc(ctx, wp.close)
	defer stopWorker()

	frameShm, shmErr := createShmRing()
	if shmErr != nil {
		d.Debug.printf("watch shm unavailable, falling back to pipe: %v", shmErr)
	} else {
		d.attachShm(frameShm)
		defer func() {
			d.detachShm(frameShm)
			frameShm.unlink()
		}()
	}

	if err := wp.in.sendJSON(msgWatchStart, watchStartReq{
		Codec:    codec,
		Decoders: decoders,
		FrameShm: frameShm.Name(),
	}); err != nil {
		return err
	}

	var (
		pliMu        sync.Mutex
		lastPLI      time.Time
		lastFrameNs  atomic.Int64
		writeStarted atomic.Int64
	)
	lastFrameNs.Store(time.Now().UnixNano())

	sendPLI := func(force bool) {
		now := time.Now()
		pliMu.Lock()
		if !force && now.Sub(lastPLI) < 400*time.Millisecond {
			pliMu.Unlock()
			return
		}
		lastPLI = now
		pliMu.Unlock()
		d.Debug.printf("request keyframe ssrc=%d", track.SSRC())
		d.Debug.failure("send PLI", pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}}))
	}

	_ = track.SetReadDeadline(time.Time{})
	workerErr := make(chan error, 1)
	go func() {
		defer func() {
			_ = track.SetReadDeadline(time.Now())
			wp.close()
		}()
		for {
			kind, payload, err := wp.out.recvFor(d)
			if err != nil {
				if ctx.Err() != nil {
					workerErr <- nil
				} else {
					workerErr <- wp.exitError(err)
				}
				return
			}
			switch kind {
			case msgYUVShmNotify, msgYUVFrame, msgSharedTexture:
				lastFrameNs.Store(time.Now().UnixNano())
				if err := d.receiveFrame(wp, frameShm, kind, payload); err != nil {
					workerErr <- err
					return
				}
			case msgWatchNeedPLI:
				sendPLI(true)
			case msgLog:
				d.Debug.printf("%s", string(payload))
			case msgError:
				workerErr <- workerError(string(payload))
				return
			}
		}
	}()

	sendPLI(true)
	go func() {
		tick := time.NewTicker(300 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if start := writeStarted.Load(); start != 0 && time.Since(time.Unix(0, start)) > 8*time.Second {
					d.Debug.printf("decoder input blocked for 8s")
					wp.close()
					return
				}
				if !d.Paused.Load() && time.Since(time.Unix(0, lastFrameNs.Load())) >= 600*time.Millisecond {
					sendPLI(false)
				}
			}
		}
	}()

	reassembler := newVideoReassembler(codec)
	var readErr error
	for ctx.Err() == nil {
		pkt, _, err := track.ReadRTP()
		if err != nil {
			readErr = err
			break
		}
		frames, needPLI := reassembler.push(pkt, time.Now())
		if needPLI {
			sendPLI(false)
		}
		for _, f := range frames {
			video.frames.Add(1)
			writeStarted.Store(time.Now().UnixNano())
			err := wp.in.sendWatchPacket(f, d.Paused.Load())
			writeStarted.Store(0)
			if err != nil {
				readErr = err
				break
			}
		}
		if readErr != nil {
			break
		}
	}
	cancelled := ctx.Err() != nil
	stop()
	wp.close()
	if err := <-workerErr; err != nil {
		return err
	}
	if cancelled {
		return nil
	}
	return readErr
}
