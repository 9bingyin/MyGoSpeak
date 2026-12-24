package live

import (
	"maps"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

type rtcPeer struct {
	*stream.Peer
	pc    *webrtc.PeerConnection
	video *peerVideo // nil when watching
}

type rtcConnections struct {
	mu    sync.Mutex
	peers map[ts.ClientID]*rtcPeer
}

func (r *rtcConnections) add(p *rtcPeer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.peers == nil {
		r.peers = make(map[ts.ClientID]*rtcPeer)
	}
	r.peers[p.ClientID()] = p
}

func (r *rtcConnections) remove(p *rtcPeer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.peers[p.ClientID()] != p {
		return false
	}
	delete(r.peers, p.ClientID())
	return true
}

type inboundVideo struct {
	ssrc   webrtc.SSRC
	codec  string
	frames atomic.Uint64
}

type videoReport struct {
	rtcp.ReceptionReport
	at time.Time
}

// RTCStats describes one transport. Loss and jitter refer to its video stream only.
type RTCStats struct {
	ReportAge                            time.Duration
	State, ICE, Route, SRTP, Codec       string
	RTT, AverageRTT, Jitter              time.Duration
	Loss                                 *float64
	Lost                                 int64
	NACK, PLI, FIR                       uint32
	Sent, Received                       uint64
	UpBPS, DownBPS, FPS                  float64
	Connected, HasRate, HasVideo, HasFPS bool
	HasFeedback                          bool
	inbound                              *inboundVideo
	peer                                 *rtcPeer
	at                                   time.Time
	frames, received                     uint64
}

// SampleRTC runs off the UI thread. Pass the last snapshot to derive interval rates.
func (d *Session) SampleRTC(only ts.ClientID, previous map[ts.ClientID]RTCStats) map[ts.ClientID]RTCStats {
	d.rtc.mu.Lock()
	var peers map[ts.ClientID]*rtcPeer
	if only == 0 {
		peers = maps.Clone(d.rtc.peers)
	} else if p := d.rtc.peers[only]; p != nil {
		peers = map[ts.ClientID]*rtcPeer{only: p}
	}
	d.rtc.mu.Unlock()
	result := make(map[ts.ClientID]RTCStats, len(peers))
	for id, p := range peers {
		result[id] = p.sample(previous[id], d.inbound.Load())
	}
	return result
}

func (p *rtcPeer) sample(prev RTCStats, inbound *inboundVideo) RTCStats {
	pc := p.pc
	state := pc.ConnectionState()
	s := RTCStats{peer: p, at: time.Now(), State: state.String(), ICE: pc.ICEConnectionState().String()}
	if state != webrtc.PeerConnectionStateConnected {
		return s
	}
	s.Connected = true
	report := pc.GetStats()
	ice := pc.SCTP().Transport().ICETransport()
	if pair, ok := ice.GetSelectedCandidatePairStats(); ok {
		s.RTT = time.Duration(pair.CurrentRoundTripTime * float64(time.Second))
		if pair.ResponsesReceived > 0 {
			s.AverageRTT = time.Duration(pair.TotalRoundTripTime * float64(time.Second) / float64(pair.ResponsesReceived))
		}
		local, lok := report[pair.LocalCandidateID].(webrtc.ICECandidateStats)
		remote, rok := report[pair.RemoteCandidateID].(webrtc.ICECandidateStats)
		if lok && rok {
			s.Route = strings.ToUpper(local.Protocol)
			if ip, err := netip.ParseAddr(local.IP); err == nil {
				if ip.Is4() {
					s.Route += " · IPv4"
				} else {
					s.Route += " · IPv6"
				}
			}
			s.Route += " · " + local.CandidateType.String() + " → " + remote.CandidateType.String()
		}
	}
	for _, entry := range report {
		switch v := entry.(type) {
		case webrtc.TransportStats:
			s.Sent, s.Received = v.BytesSent, v.BytesReceived
			s.SRTP = strings.TrimPrefix(v.SRTPCipher, "SRTP_")
		case webrtc.InboundRTPStreamStats:
			if inbound != nil && v.Kind == "video" && v.SSRC == inbound.ssrc && v.PacketsReceived != 0 {
				s.inbound = inbound
				s.Codec = inbound.codec
				s.frames = inbound.frames.Load()
				s.HasVideo, s.HasFeedback = true, true
				s.received = uint64(v.PacketsReceived)
				s.Lost = int64(v.PacketsLost)
				s.Jitter = time.Duration(v.Jitter * float64(time.Second))
				s.NACK, s.PLI, s.FIR = v.NACKCount, v.PLICount, v.FIRCount
			}
		}
	}
	if p.video != nil {
		s.sampleOutbound(p.video)
	}
	s.interval(prev)
	return s
}

func (s *RTCStats) sampleOutbound(video *peerVideo) {
	idx := video.trackIndex()
	s.Codec = video.codecs[idx]
	s.frames = video.frames[idx].Load()
	if video.feedbackClosed.Load() {
		return
	}
	s.HasFeedback = true
	s.NACK, s.PLI, s.FIR = video.nack.Load(), video.pli.Load(), video.fir.Load()
	if rr := video.report.Load(); rr != nil {
		s.HasVideo = true
		s.ReportAge = max(0, s.at.Sub(rr.at))
		// TotalLost is a signed 24-bit RTCP field.
		s.Lost = int64(int32(rr.TotalLost<<8) >> 8)
		s.Jitter = time.Duration(rr.Jitter) * time.Second / videoClockRate
		loss := float64(rr.FractionLost) / 256
		s.Loss = &loss
	}
}

func (s *RTCStats) interval(prev RTCStats) {
	seconds := s.at.Sub(prev.at).Seconds()
	if prev.peer != s.peer || !prev.Connected || seconds <= 0 {
		return
	}
	if s.Sent >= prev.Sent && s.Received >= prev.Received {
		s.HasRate = true
		s.UpBPS = float64(s.Sent-prev.Sent) * 8 / seconds
		s.DownBPS = float64(s.Received-prev.Received) * 8 / seconds
	}
	if s.inbound != prev.inbound {
		return
	}
	if s.Codec != "" && s.Codec == prev.Codec && s.frames >= prev.frames {
		s.HasFPS = true
		s.FPS = float64(s.frames-prev.frames) / seconds
	}
	if s.received > 0 && prev.received > 0 && s.received >= prev.received {
		lost := max(0, s.Lost-prev.Lost)
		if total := float64(s.received-prev.received) + float64(lost); total > 0 {
			loss := float64(lost) / total
			s.Loss = &loss
		}
	}
}

// FrameSize uses the encoder input even while local preview is paused.
// On the receiving side it reads the decoded frame on the UI thread.
func (d *Session) FrameSize() (int, int) {
	if status := d.publishStatus.Load(); status != nil {
		return status.Width, status.Height
	}
	if d.shown == nil {
		return 0, 0
	}
	return d.shown.image.Width, d.shown.image.Height
}
