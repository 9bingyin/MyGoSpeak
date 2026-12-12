package live

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"teamspeak-client/internal/audioengine"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

func TestPreviewPauseKeepsRTP(t *testing.T) {
	if err := load(); err != nil {
		t.Skip(err)
	}
	cfg := Config{Settings: Settings{Codec: H264, Height: 360, SoftwareOnly: true}.Normalize(), Source: Source{input: "videotestsrc is-live=true"}}
	options, err := Probe(cfg.Settings)
	if err != nil || len(options[0].Encoders) == 0 {
		t.Skip("H.264 encoder unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p, err := cfg.video(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	var d Display
	done := make(chan error, 2)
	packets := make(chan uint32, 1)
	go func() { done <- d.show(ctx, p, nil) }()
	go func() {
		done <- p.readPackets(ctx, func(data []byte) error {
			var pkt rtp.Packet
			if err := pkt.Unmarshal(data); err != nil {
				return err
			}
			if pkt.Marker {
				select {
				case packets <- pkt.Timestamp:
				default:
				}
			}
			return nil
		})
	}()
	defer func() { cancel(); <-done; <-done }()
	for d.Image.Load() == nil && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if d.Image.Load() == nil {
		t.Fatal("no preview")
	}
	d.Paused.Store(true)
	time.Sleep(100 * time.Millisecond)
	still := d.Image.Load()
	for range 8 {
		select {
		case <-packets:
		case <-ctx.Done():
			t.Fatal("RTP stopped while paused")
		}
	}
	if d.Image.Load() != still {
		t.Fatal("preview continued")
	}
	d.Paused.Store(false)
	for d.Image.Load() == still && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if d.Image.Load() == still {
		t.Fatal("preview did not resume")
	}
}

func TestH264KeyframeOnRequest(t *testing.T) {
	cfg := Config{Settings: Settings{Codec: H264, Height: 360, SoftwareOnly: true}.Normalize(), Source: Source{input: "videotestsrc is-live=true pattern=ball"}}
	options, err := Probe(cfg.Settings)
	if err != nil || len(options[0].Encoders) == 0 {
		t.Skip("H.264 encoder unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p, err := cfg.video(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	var depay codecs.H264Packet
	frames := 0
	keyframes := 0
	var idr bool
	var sps, pps int
	err = p.readPackets(ctx, func(data []byte) error {
		var pkt rtp.Packet
		if err := pkt.Unmarshal(data); err != nil {
			return err
		}
		payload, err := depay.Unmarshal(pkt.Payload)
		if err != nil {
			return err
		}
		for nal := range bytes.SplitSeq(payload, []byte{0, 0, 0, 1}) {
			if len(nal) == 0 {
				continue
			}
			switch nal[0] & 31 {
			case 7:
				sps++
			case 8:
				pps++
			case 5:
				idr = true
			}
		}
		if pkt.Marker {
			if idr {
				if sps != 1 || pps != 1 {
					t.Fatalf("IDR frame has %d SPS and %d PPS", sps, pps)
				}
				keyframes++
				idr = false
			}
			frames++
			sps, pps = 0, 0
			if frames == 3 && !p.forceKeyframe(false) {
				t.Fatal("encoder rejected keyframe request")
			}
			if frames == 12 {
				cancel()
			}
		}
		return nil
	})
	if err != context.Canceled || keyframes < 2 {
		t.Fatalf("got %d keyframes in %d frames: %v", keyframes, frames, err)
	}
}

func TestVideoPaddingOnResize(t *testing.T) {
	if err := load(); err != nil {
		t.Skip(err)
	}
	if !available("videotestsrc") || !available("videobox") {
		t.Skip("GStreamer test source or videobox unavailable")
	}
	sizes := [][2]int{{321, 181}, {322, 182}, {321, 182}, {322, 181}, {320, 180}}
	spec := "concat name=join" + alignVideo + " ! videoconvert ! video/x-raw,format=RGBA ! appsink name=frames sync=false max-buffers=1 wait-on-eos=false"
	for _, size := range sizes {
		spec += fmt.Sprintf(" videotestsrc pattern=white num-buffers=1 ! video/x-raw,format=I420,width=%d,height=%d ! join.", size[0], size[1])
	}
	p, err := startPipeline(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for _, size := range sizes {
		frame, err := p.frame(2*time.Second, nil)
		if err != nil || frame == nil {
			t.Fatalf("missing frame %v: %v", size, err)
		}
		w, h := size[0], size[1]
		if frame.Rect.Dx() != w+w%2 || frame.Rect.Dy() != h+h%2 {
			t.Fatalf("source %v became %v", size, frame.Rect)
		}
		for y := 0; y < frame.Rect.Dy(); y++ {
			for x := 0; x < frame.Rect.Dx(); x++ {
				if white := frame.RGBAAt(x, y).R > 128; white != (x < w && y < h) {
					t.Fatalf("source %v, incorrect padding at (%d, %d)", size, x, y)
				}
			}
		}
	}
}

func TestMediaErrorsKeepNativeDetails(t *testing.T) {
	if err := load(); err != nil {
		t.Skip(err)
	}
	_, err := startPipeline("missingliveencoder ! fakesink")
	if err == nil || !strings.Contains(err.Error(), "missingliveencoder") {
		t.Fatalf("missing parser detail: %v", err)
	}
	if !available("videotestsrc") {
		t.Skip("GStreamer test source unavailable")
	}
	p, err := startPipeline("videotestsrc ! identity name=brokenencoder error-after=1 ! appsink name=frames")
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	_, err = p.frame(2*time.Second, nil)
	if err == nil || !strings.Contains(err.Error(), "brokenencoder") {
		t.Fatalf("missing pipeline detail: %v", err)
	}
}

func TestTS6AnswerMatchesOfferVersion(t *testing.T) {
	var log DebugLog
	sender, err := log.connection([]string{AV1, H264}, webrtc.RTPTransceiverDirectionSendonly)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if _, err := sender.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := sender.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	offer.SDP = strings.ReplaceAll(offer.SDP, "profile-level-id=42e01f", "profile-level-id=640c1f")
	request, err := offer.Unmarshal()
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := log.connection(Codecs, webrtc.RTPTransceiverDirectionRecvonly)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	for _, version := range []uint64{2, 3} {
		request.Origin.SessionVersion = version
		wire, err := request.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		answer, err := answerOffer(viewer, string(wire))
		if err != nil {
			t.Fatal(err)
		}
		reply, err := (&webrtc.SessionDescription{SDP: answer}).Unmarshal()
		if err != nil {
			t.Fatal(err)
		}
		local, err := viewer.LocalDescription().Unmarshal()
		if err != nil {
			t.Fatal(err)
		}
		if reply.Origin.SessionVersion != version || reply.Origin.SessionID != local.Origin.SessionID {
			t.Fatalf("invalid TS6 answer for offer version %d", version)
		}
		if !strings.Contains(answer, "profile-level-id=640c1f") || !strings.Contains(answer, "AV1/90000") {
			t.Fatal("expected both constrained high H.264 and AV1")
		}
		if strings.Count(answer, " rtx/90000") != 2 {
			t.Fatal("missing RTX for AV1 or H.264")
		}
	}
}

// The TS6 viewer creates both transceivers before receiving the offer. It can
// answer with just H.264 even when the publisher prefers HEVC.
func TestTS6ViewerSelectsH264AndOpus(t *testing.T) {
	settings := Settings{Codec: HEVC}.Normalize()
	options, err := Probe(settings)
	if err != nil || len(options[0].Encoders) == 0 {
		t.Skip("H.264 encoder unavailable")
	}
	video, err := newVideoTrack(settings)
	if err != nil {
		t.Fatal(err)
	}
	audio, err := webrtc.NewTrackLocalStaticRTP(opus, "audio", mediaStreamID)
	if err != nil {
		t.Fatal(err)
	}
	var log DebugLog
	sender, err := log.connection(video.codecs, webrtc.RTPTransceiverDirectionSendonly)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	viewer, err := log.connection([]string{H264}, webrtc.RTPTransceiverDirectionRecvonly)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	for _, pc := range []*webrtc.PeerConnection{sender, viewer} {
		if err := pc.SetConfiguration(webrtc.Configuration{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := viewer.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	offer, err := log.offer(sender, &peerVideo{video, ctx, cancel}, audio)
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	answer, err := answerOffer(viewer, offer.SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	if video.viewers.Load() != 1 || !strings.Contains(answer, "opus/48000/2") || strings.Count(answer, "a=recvonly") != 2 {
		t.Fatalf("expected H.264 fallback and Opus, got %s", answer)
	}
	for i, tr := range viewer.GetTransceivers() {
		track := tr.Receiver().Track()
		if track == nil || track.StreamID() != "stream-p2p-av" || track.ID() != []string{"video", "audio"}[i] {
			t.Fatalf("unexpected remote track at index %d", i)
		}
	}
}

type testAudioProvider struct{}

func (testAudioProvider) OpenBroadcastAudio([]string, []float64) (audioengine.BroadcastAudio, error) {
	return nil, nil
}

func TestOpusClockFollowsSamples(t *testing.T) {
	if err := load(); err != nil || !available("opusenc") || !available("rtpopuspay") {
		t.Skip("GStreamer Opus unavailable")
	}
	mix := AudioMix{Provider: testAudioProvider{}, IDs: []string{"test"}, Volume: 1}
	p, _, err := mix.open(128)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	// Push a burst so the wall clock cannot accidentally match the media clock.
	pcm := make([]byte, 2*audioengine.FrameBytes)
	const frames = 10
	for range frames {
		if err := p.send(pcm); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var previous uint32
	count := 0
	err = p.readPackets(ctx, func(data []byte) error {
		var packet rtp.Packet
		if err := packet.Unmarshal(data); err != nil {
			return err
		}
		// The first interval includes the Opus encoder's pre-skip.
		if delta := packet.Timestamp - previous; count >= 2 && delta != audioengine.FrameSamples {
			return fmt.Errorf("packet %d advanced by %d samples", count, delta)
		}
		previous = packet.Timestamp
		count++
		if count == frames {
			cancel()
		}
		return nil
	})
	if count != frames || err != context.Canceled {
		t.Fatalf("Opus packets %d/%d: %v", count, frames, err)
	}
}
