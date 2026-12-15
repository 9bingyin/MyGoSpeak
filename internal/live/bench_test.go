package live

import (
	"testing"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

func BenchmarkConvertBGRAToI420_1080p(b *testing.B) {
	eng, err := liveengine.NewEngine()
	if err != nil {
		b.Skipf("liveengine unavailable: %v", err)
	}
	defer func() { _ = eng.Close() }()

	const w, h = 1920, 1080
	srcBuf := native.NewBuffer(w * h * 4)
	bgra := srcBuf.Bytes()
	for i := 0; i < len(bgra); i += 4 {
		bgra[i], bgra[i+1], bgra[i+2], bgra[i+3] = 246, 249, 240, 255
	}
	dstBuf := native.NewBuffer(w * h * 3 / 2)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		info, err := eng.ConvertBGRAToI420(w, h, w*4, srcBuf, len(bgra), 1080, dstBuf)
		if err != nil || !info.HasFrame {
			b.Fatalf("ConvertBGRAToI420: %+v %v", info, err)
		}
	}
}

func BenchmarkDecodeH264_720p(b *testing.B) {
	opts, err := probeDirect(Settings{SoftwareOnly: true}.Normalized())
	if err != nil || len(opts[0].Encoders) == 0 || len(opts[0].Decoders) == 0 {
		b.Skipf("H.264 encoder/decoder unavailable: %v", err)
	}
	eng, err := liveengine.NewEngine()
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	const w, h = 1280, 720
	enc, err := eng.OpenVideoEncoder(liveengine.VideoEncoderConfig{
		Codec: H264, Backend: opts[0].Encoders[0], Width: w, Height: h, FPS: 30, Kbps: 3000,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = enc.Close() }()

	yuvBuf := native.NewBuffer(w * h * 3 / 2)
	encOut := native.NewBuffer(initialEncodedBufBytes)
	var pktBytes []byte
	for i := range 5 {
		batch, err := enc.EncodeI420(w, h, yuvBuf, int64(i)*33333, i == 0, encOut)
		if err != nil {
			b.Fatal(err)
		}
		if len(batch.Packets) > 0 {
			p0 := batch.Packets[0]
			pktBytes = append([]byte(nil), encOut.Bytes()[p0.Offset:p0.Offset+p0.Size]...)
			break
		}
	}
	if len(pktBytes) == 0 {
		b.Fatal("encoder produced no packet")
	}

	dec, err := eng.OpenVideoDecoder(liveengine.VideoDecoderConfig{
		Codec: H264, Backend: opts[0].Decoders[0],
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = dec.Close() }()

	inBuf := native.NewBuffer(len(pktBytes))
	copy(inBuf.Bytes(), pktBytes)
	dstBuf := native.NewBuffer(w * h * 3 / 2)

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		info, err := dec.Decode(inBuf, len(pktBytes), int64(i)*33333, dstBuf)
		if err != nil || !info.HasFrame {
			b.Fatalf("Decode: %+v %v", info, err)
		}
	}
}

func BenchmarkYUVFrameIPC_1080p(b *testing.B) {
	const w, h = 1920, 1080
	info := liveengine.YUVFrameInfo{
		HasFrame: true,
		Format:   "i420",
		Width:    w,
		Height:   h,
		YStride:  w,
		UStride:  w / 2,
		VStride:  w / 2,
		YLen:     w * h,
		ULen:     (w / 2) * (h / 2),
		VLen:     (w / 2) * (h / 2),
		Matrix:   "bt709",
	}
	pixels := make([]byte, info.YLen+info.ULen+info.VLen)
	reader, err := createShmRing()
	if err != nil {
		b.Fatal(err)
	}
	defer reader.unlink()
	writer, err := openShmRing(reader.Name())
	if err != nil {
		b.Fatal(err)
	}
	var d Session
	d.attachShm(reader)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !writer.WriteInfo(info, pixels) {
			b.Fatal("WriteInfo failed")
		}
		if !d.ConsumeFrame(func(*Frame) {}) {
			b.Fatal("ConsumeFrame returned false")
		}
	}
}
