package live

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"mygospeak/internal/liveengine"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == MediaWorkerArg {
		RunMediaWorker()
		return
	}
	os.Exit(m.Run())
}

func TestBroadcastDefaults(t *testing.T) {
	for height, kbps := range map[int]int{480: 1500, 720: 3000, 1080: 5000} {
		got := Settings{Height: height}.Normalized()
		if got.Height != height || got.FPS != 30 || got.Kbps != kbps {
			t.Errorf("%dp: got %+v", height, got)
		}
	}
	if got := (Settings{}).Normalized(); got.Height != 720 || got.Kbps != 3000 {
		t.Errorf("default: %+v", got)
	}
	custom := Settings{Height: 1080, FPS: 60, Kbps: 8700, Codec: HEVC, AudioKbps: 192}
	if got := custom.Normalized(); got != custom {
		t.Errorf("custom settings changed: %+v", got)
	}
}

func TestSubprocessProbeAndWorkerCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Clear cache to force a real subprocess probe.
	m := new(Manager)

	opts, err := m.ProbeContext(ctx, Settings{SoftwareOnly: true}.Normalized())
	if err != nil {
		t.Fatalf("subprocess probe failed: %v", err)
	}
	if len(opts[0].Decoders) == 0 {
		t.Fatal("expected at least one H.264 decoder from worker probe")
	}
	active, _, lastCleanup := m.MediaStats()
	if active != 0 {
		t.Fatalf("expected 0 active workers after probe, got %d", active)
	}
	if lastCleanup.IsZero() {
		t.Fatal("expected lastCleanup timestamp to be recorded after worker exit")
	}
}

func TestWorkerErrorPreservesMacCaptureSentinel(t *testing.T) {
	if got := workerError(ErrMacCapture.Error()); got != ErrMacCapture {
		t.Fatalf("worker error lost its identity: %v", got)
	}
}

func TestH264EncodeRTPReassembleDecodeAndColor(t *testing.T) {
	opts, err := probeDirect(Settings{SoftwareOnly: true}.Normalized())
	if err != nil || len(opts[0].Encoders) == 0 || len(opts[0].Decoders) == 0 {
		t.Skipf("H.264 encoder/decoder unavailable: %v", err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// Exact light background color from earlier Windows sRGB->Linear regression test:
	// BGRA=(246, 249, 240, 255) -> RGB=(240, 249, 246). BT.709 limited-range Y should be ~225.
	bgraPixel := []byte{246, 249, 240, 255}
	w, h := 321, 181
	bgra := bytes.Repeat(bgraPixel, w*h)

	yuv, err := eng.ConvertBGRAToI420(w, h, w*4, bgra, 0)
	if err != nil {
		t.Fatal(err)
	}
	if yuv.Width%2 != 0 || yuv.Height%2 != 0 {
		t.Fatalf("ConvertBGRAToI420 returned odd size %dx%d", yuv.Width, yuv.Height)
	}

	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec:   H264,
		Backend: opts[0].Encoders[0],
		Width:   yuv.Width,
		Height:  yuv.Height,
		FPS:     30,
		Kbps:    2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	dec, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{
		Codec:   H264,
		Backend: opts[0].Decoders[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dec.Close() }()

	pktzr := newVideoPacketizer(H264)
	reasm := newVideoReassembler(H264)
	var decoded []liveengine.YUVFrame
	var input encoderInput
	for i := range 5 {
		yuv.PTSUs = int64(i) * 33333
		pkts, err := input.encode(enc, yuv, i == 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ep := range pkts {
			for _, rp := range pktzr.packetize(ep.Data, ep.PTSUs) {
				frames, _ := reasm.push(rp, time.Now())
				for _, af := range frames {
					out, err := dec.Decode(af.data, af.ptsUs)
					if err != nil {
						t.Fatal(err)
					}
					decoded = append(decoded, out...)
				}
			}
		}
	}
	if len(decoded) == 0 {
		t.Fatal("no decoded frames received after RTP round-trip")
	}
	last := decoded[len(decoded)-1]
	if last.Width != yuv.Width || last.Height != yuv.Height {
		t.Fatalf("decoded size %dx%d, want %dx%d", last.Width, last.Height, yuv.Width, yuv.Height)
	}
	// Check center pixel Y luma (BT.709 limited range for RGB(240,249,246) is ~228; linear-darkened would be ~212).
	centerY := last.Y[(last.Height/2)*last.YStride+(last.Width/2)]
	if centerY < 220 || centerY > 235 {
		t.Fatalf("unexpected decoded luma Y=%d for sRGB(240,249,246), want ~228", centerY)
	}
}

func TestPublishEncoderReopensAfterLastViewerLeaves(t *testing.T) {
	opts, err := probeDirect(Settings{SoftwareOnly: true}.Normalized())
	if err != nil || len(opts[0].Encoders) == 0 {
		t.Skipf("H.264 encoder unavailable: %v", err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	f, err := eng.ConvertBGRAToI420(320, 180, 320*4, make([]byte, 320*180*4), 0)
	if err != nil {
		t.Fatal(err)
	}
	enc := publishEncoder{
		engine: eng, settings: Settings{Codec: H264}.Normalized(), log: t.Logf,
		candidates: []string{"missing_encoder", opts[0].Encoders[0]},
	}
	defer enc.close()
	for range 2 {
		packets, err := enc.encode(f, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(packets) == 0 || !packets[0].Keyframe {
			t.Fatal("expected a decodable keyframe on join")
		}
		enc.close()
		if len(enc.candidates) != 1 || enc.candidates[0] != opts[0].Encoders[0] {
			t.Fatalf("unexpected candidates after close: %v", enc.candidates)
		}
	}
}

func TestH264KeyframeOnRequest(t *testing.T) {
	opts, err := probeDirect(Settings{SoftwareOnly: true}.Normalized())
	if err != nil || len(opts[0].Encoders) == 0 {
		t.Skipf("H.264 encoder unavailable: %v", err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec:   H264,
		Backend: opts[0].Encoders[0],
		Width:   320,
		Height:  180,
		FPS:     30,
		Kbps:    1500,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	bgra := make([]byte, 320*180*4)
	keyframes := 0
	for i := range 10 {
		// Vary frame brightness slightly so encoder produces non-empty slices.
		for j := 0; j < len(bgra); j += 4 {
			bgra[j] = byte((i * 23) & 0xff)
			bgra[j+1] = byte((i * 41) & 0xff)
			bgra[j+2] = byte((i * 17) & 0xff)
			bgra[j+3] = 255
		}
		force := i == 0 || i == 4
		pkts, err := enc.EncodeBGRA(320, 180, 320*4, bgra, int64(i)*33333, force)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pkts {
			var sps, pps, idr int
			for nal := range bytes.SplitSeq(p.Data, []byte{0, 0, 1}) {
				if len(nal) == 0 {
					continue
				}
				switch nal[0] & 0x1f {
				case 7:
					sps++
				case 8:
					pps++
				case 5:
					idr++
				}
			}
			if idr > 0 {
				if sps == 0 || pps == 0 {
					t.Fatalf("frame %d IDR missing SPS/PPS (sps=%d pps=%d)", i, sps, pps)
				}
				keyframes++
			}
		}
	}
	if keyframes < 2 {
		t.Fatalf("got %d keyframes with forced request, want >= 2", keyframes)
	}
}

func TestVideoResyncAfterLostFragment(t *testing.T) {
	r := newVideoReassembler(H264)
	now := time.Now()
	push := func(seq uint16, ts uint32, marker bool, payload ...byte) []assembledFrame {
		frames, _ := r.push(&rtp.Packet{SequenceNumber: seq, Timestamp: ts, Marker: marker, Payload: payload}, now)
		return frames
	}
	push(1, 1, false, 0x7c, 0x85, 0xba, 0xad)
	push(3, 2, false, 0x67, 1)
	now = now.Add(time.Second)
	push(4, 2, false, 0x68, 2)
	push(5, 2, false, 0x7c, 0x85, 3)
	frames := push(6, 2, true, 0x7c, 0x45, 4)
	if len(frames) != 1 || !bytes.HasSuffix(frames[0].data, []byte{0x65, 3, 4}) {
		t.Fatalf("stale fragment after loss: %v", frames)
	}
}

func TestVideoReordersSplitHeadersAcrossWrap(t *testing.T) {
	r := newVideoReassembler(H264)
	const ts = 0xfffffff0
	push := func(seq uint16, timestamp uint32, nal, value byte) []assembledFrame {
		frames, _ := r.push(&rtp.Packet{SequenceNumber: seq, Timestamp: timestamp, Marker: true, Payload: []byte{nal, value}}, time.Now())
		return frames
	}
	push(65534, ts, 0x67, 1)
	if frames := push(0, ts, 0x65, 3); len(frames) != 0 {
		t.Fatal("released IDR before PPS")
	}
	frames := push(65535, ts, 0x68, 2)
	want := []byte{0, 0, 0, 1, 0x67, 1, 0, 0, 0, 1, 0x68, 2, 0, 0, 0, 1, 0x65, 3}
	if len(frames) != 1 || !frames[0].keyframe || !bytes.Equal(frames[0].data, want) {
		t.Fatalf("reassembled keyframe: %v", frames)
	}
	if frames := push(1, 8984, 0x41, 4); len(frames) != 1 || frames[0].ptsUs != 100000 {
		t.Fatalf("timestamp after wrap: %v", frames)
	}
}

func TestVideoDropsUnterminatedFrame(t *testing.T) {
	r := newVideoReassembler(H264)
	now := time.Now()
	r.push(&rtp.Packet{SequenceNumber: 1, Payload: []byte{0x7c, 0x85, 1}}, now)
	frames, pli := r.push(&rtp.Packet{SequenceNumber: 2, Payload: []byte{0x7c, 0x05, 2}}, now.Add(3*time.Second))
	if !pli || len(frames) != 0 || r.depacketizer != nil {
		t.Fatal("retained incomplete FU-A after timeout")
	}
}

func TestVideoDynamicResize(t *testing.T) {
	opts, err := probeDirect(Settings{SoftwareOnly: true}.Normalized())
	if err != nil || len(opts[0].Encoders) == 0 || len(opts[0].Decoders) == 0 {
		t.Skip("H.264 encoder/decoder unavailable")
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec:   H264,
		Backend: opts[0].Encoders[0],
		Width:   322, Height: 182,
		FPS:  30,
		Kbps: 1500,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	dec, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{
		Codec:   H264,
		Backend: opts[0].Decoders[0],
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dec.Close() }()

	sizes := [][2]int{{321, 181}, {322, 182}, {321, 182}, {320, 180}, {160, 160}, {240, 320}}
	for idx, sz := range sizes {
		bgra := bytes.Repeat([]byte{200, 180, 160, 255}, sz[0]*sz[1])
		f, err := eng.ConvertBGRAToI420(sz[0], sz[1], sz[0]*4, bgra, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.PTSUs = int64(idx) * 33333
		pkts, err := new(encoderInput).encode(enc, f, true)
		if err != nil {
			t.Fatalf("resize %v encode failed: %v", sz, err)
		}
		if len(pkts) == 0 {
			t.Fatalf("resize %v produced no packets", sz)
		}
		frames, err := dec.Decode(pkts[0].Data, pkts[0].PTSUs)
		if err != nil {
			t.Fatalf("resize %v decode failed: %v", sz, err)
		}
		if len(frames) == 0 {
			t.Fatalf("resize %v produced no decoded frame", sz)
		}
		if frames[0].Width != f.Width || frames[0].Height != f.Height || frames[0].Width%2 != 0 || frames[0].Height%2 != 0 {
			t.Fatalf("resize %v decoded incorrect frame %dx%d", sz, frames[0].Width, frames[0].Height)
		}
	}
}

func TestYUVBinaryRoundTrip(t *testing.T) {
	in := liveengine.YUVFrame{
		Format:    "nv12",
		Width:     4,
		Height:    2,
		Y:         []byte{10, 20, 30, 40, 50, 60, 70, 80},
		U:         []byte{128, 129, 130, 131},
		YStride:   4,
		UStride:   4,
		Matrix:    "bt709",
		FullRange: false,
		PTSUs:     1234567,
	}
	var buf bytes.Buffer
	if err := newIPCWriter(&buf).sendYUV(in); err != nil {
		t.Fatal(err)
	}
	kind, raw, err := newIPCReader(&buf).recv()
	if err != nil || kind != msgYUVFrame {
		t.Fatalf("YUV IPC: %d %v", kind, err)
	}
	out, err := decodeYUVPayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if out.Format != "nv12" || out.Matrix != "bt709" || out.FullRange || out.PTSUs != in.PTSUs {
		t.Fatalf("metadata mismatch: %+v pts=%d", out, out.PTSUs)
	}
	if !bytes.Equal(out.Planes[0], in.Y) || !bytes.Equal(out.Planes[1], in.U) {
		t.Fatal("plane bytes mismatch")
	}
	in.UStride = 2
	if err := newIPCWriter(&buf).sendYUV(in); err != nil {
		t.Fatal(err)
	}
	_, raw, err = newIPCReader(&buf).recv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeYUVPayload(raw); err == nil {
		t.Fatal("accepted truncated NV12 chroma stride")
	}
}

func TestDisplayReusesOnlyReplacedFrames(t *testing.T) {
	var wire bytes.Buffer
	w := newIPCWriter(&wire)
	for i := range 3 {
		f := liveengine.YUVFrame{Width: 2, Height: 2, YStride: 2, UStride: 1, VStride: 1, Y: []byte{byte(i), 0, 0, 0}, U: []byte{128}, V: []byte{128}}
		if err := w.sendYUV(f); err != nil {
			t.Fatal(err)
		}
	}
	reader := newIPCReader(&wire)
	var d Session
	var first []byte
	for i := range 3 {
		_, buf, err := reader.recvFor(&d)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = buf
		} else if (&buf[0] == &first[0]) != (i == 2) {
			t.Fatalf("unexpected buffer reuse at frame %d", i)
		}
		if err := d.queueFrame(buf); err != nil {
			t.Fatal(err)
		}
		if !d.ConsumeFrame(func(*Frame) {}) || d.shown.image.Planes[0][0] != byte(i) {
			t.Fatal("frame was lost")
		}
	}
	d.ClearFrames()
	if d.shown != nil || d.spare.Load() != nil || d.pending.Load() != nil {
		t.Fatal("display retained frame storage")
	}
}

func TestOpusPacketizerClockFollowsSamples(t *testing.T) {
	p := newOpusPacketizer()
	var prev uint32
	samples := []int{960, 480, 240, 960}
	for i, n := range samples {
		pkt := p.packetize([]byte{0xf8, 0xff, 0xfe}, n)
		if pkt == nil {
			t.Fatal("nil opus RTP packet")
		}
		if i > 0 && pkt.Timestamp-prev != uint32(samples[i-1]) {
			t.Fatalf("packet %d timestamp delta = %d, want %d", i, pkt.Timestamp-prev, samples[i-1])
		}
		prev = pkt.Timestamp
	}
}

func TestTS6AnswerMatchesOfferVersion(t *testing.T) {
	var log DebugLog
	sender, err := log.connection([]string{AV1, H264})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	if _, err := sender.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := sender.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	request, err := offer.Unmarshal()
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := log.connection(Codecs)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = viewer.Close() }()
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

// TS6 creates video and audio transceivers before receiving the offer.
func TestTS6PublisherNegotiatesConstrainedHighH264(t *testing.T) {
	for _, tc := range []struct {
		name, codec, profile string
	}{
		{"from_hevc", HEVC, "640c1f"},
		{"from_h264", H264, "640c1f"},
		{"level_4_1", H264, "640c29"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			settings := Settings{Codec: tc.codec}.Normalized()
			var h264Enc []string
			if tc.codec == HEVC {
				h264Enc = []string{"libopenh264"}
			}
			video, err := newVideoTrack(settings, h264Enc)
			if err != nil {
				t.Fatal(err)
			}
			audio, err := webrtc.NewTrackLocalStaticRTP(opus, "audio", mediaStreamID)
			if err != nil {
				t.Fatal(err)
			}
			var log DebugLog
			sender, err := log.connection(video.codecs)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = sender.Close()
				if video.viewers != [2]int{} {
					t.Errorf("viewers after close: %v", video.viewers)
				}
			}()
			if err := sender.SetConfiguration(webrtc.Configuration{}); err != nil {
				t.Fatal(err)
			}
			viewer := h264Viewer(t, tc.profile)
			defer func() { _ = viewer.Close() }()
			got := make(chan *webrtc.TrackRemote, 1)
			viewer.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { got <- track })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			offer, err := log.offer(sender, &peerVideo{videoTrack: video}, audio)
			if err != nil {
				t.Fatal(err)
			}
			if err := sender.SetLocalDescription(offer); err != nil {
				t.Fatal(err)
			}
			gathered := func(pc *webrtc.PeerConnection) *webrtc.SessionDescription {
				select {
				case <-webrtc.GatheringCompletePromise(pc):
					return pc.LocalDescription()
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			answer, err := answerOffer(viewer, gathered(sender).SDP)
			if err != nil {
				t.Fatal(err)
			}
			if err := sender.SetRemoteDescription(*gathered(viewer)); err != nil {
				t.Fatal(err)
			}
			if strings.Count(offer.SDP, "profile-level-id=") != 1 || !strings.Contains(offer.SDP, "profile-level-id=640c1f") {
				t.Fatal("expected only Constrained High in the offer")
			}
			if !strings.Contains(answer, "opus/48000/2") || strings.Count(answer, "a=recvonly") != 2 {
				t.Fatal("expected video and Opus receive tracks")
			}
			for i, tr := range viewer.GetTransceivers() {
				track := tr.Receiver().Track()
				if track == nil || track.StreamID() != "stream-p2p-av" || track.ID() != []string{"video", "audio"}[i] {
					t.Fatalf("unexpected remote track at index %d", i)
				}
			}
			out := video.TrackLocalStaticRTP
			want := [2]int{1, 0}
			if tc.codec == HEVC {
				want = [2]int{0, 1}
				out = video.h264
			}
			if video.viewers != want {
				t.Fatalf("negotiated viewers %v, want %v", video.viewers, want)
			}
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			pkt := rtp.Packet{Version: 2, Marker: true, Payload: []byte{0x65, 0x88, 0x84}}
			for {
				select {
				case <-ctx.Done():
					t.Fatalf("no video RTP, connection state %s", sender.ConnectionState())
				case <-tick.C:
					pkt.SequenceNumber++
					pkt.Timestamp += 1800
					if err := out.WriteRTP(&pkt); err != nil {
						t.Fatal(err)
					}
				case track := <-got:
					if track.Codec().MimeType != webrtc.MimeTypeH264 || !strings.Contains(track.Codec().SDPFmtpLine, "profile-level-id=640c1f") {
						t.Fatalf("got PT %d (%s), want H.264 640c1f", track.PayloadType(), track.Codec().SDPFmtpLine)
					}
					return
				}
			}
		})
	}
}

func h264Viewer(t *testing.T, profile string) *webrtc.PeerConnection {
	t.Helper()
	var engine webrtc.MediaEngine
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: opus, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile}
	if err := engine.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 102}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatal(err)
	}
	pc, err := webrtc.NewAPI(webrtc.WithMediaEngine(&engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			_ = pc.Close()
			t.Fatal(err)
		}
	}
	return pc
}
