package live

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

const (
	msgProbeReq byte = iota + 1
	msgProbeResp
	msgListSourcesReq
	msgListSourcesResp
	msgPreviewOpen
	msgPublishStart
	msgPublishReady
	msgPublishStatus
	msgPublishCtrl
	msgWatchStart
	msgWatchPacket
	msgWatchHiddenPacket
	msgWatchNeedPLI
	msgYUVFrame
	msgYUVShmNotify
	msgEncodedVideo
	msgEncodedAudio
	msgLog
	msgError
	msgDone
	msgProbeReady
	msgSharedTexture
	msgPublishUpdated
	msgAudioStatus
	msgTrackError
	msgPreviewIdle
)

const maxIPCMessageSize = 64 << 20

type ipcWriter struct {
	mu sync.Mutex
	w  *bufio.Writer
}

func newIPCWriter(w io.Writer) *ipcWriter {
	return &ipcWriter{w: bufio.NewWriterSize(w, 32*1024)}
}

func (iw *ipcWriter) send(kind byte, parts ...[]byte) error {
	size := 0
	for _, part := range parts {
		size += len(part)
	}
	if size > maxIPCMessageSize {
		return fmt.Errorf("ipc frame too large: %d", size)
	}
	iw.mu.Lock()
	defer iw.mu.Unlock()
	var hdr [5]byte
	hdr[0] = kind
	binary.LittleEndian.PutUint32(hdr[1:], uint32(size))
	if _, err := iw.w.Write(hdr[:]); err != nil {
		return err
	}
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		if _, err := iw.w.Write(part); err != nil {
			return err
		}
	}
	return iw.w.Flush()
}

func (iw *ipcWriter) sendError(err error) {
	_ = iw.send(msgError, []byte(err.Error()))
}

func (iw *ipcWriter) sendJSON(kind byte, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return iw.send(kind, data)
}

type ipcReader struct {
	r *bufio.Reader
}

func newIPCReader(r io.Reader) *ipcReader {
	return &ipcReader{r: bufio.NewReaderSize(r, 32*1024)}
}

func (ir *ipcReader) recv() (byte, []byte, error) {
	return ir.recvFor(nil)
}

func (ir *ipcReader) recvFor(d *Session) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(ir.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[1:])
	if n > maxIPCMessageSize {
		return 0, nil, fmt.Errorf("ipc frame too large: %d", n)
	}
	if n == 0 {
		return hdr[0], nil, nil
	}
	var buf []byte
	if d != nil && hdr[0] == msgYUVFrame {
		if spare := d.spare.Swap(nil); spare != nil && len(spare.payload) == int(n) {
			buf = spare.payload
		}
	}
	if buf == nil {
		buf = make([]byte, n)
	}
	if _, err := io.ReadFull(ir.r, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}

const yuvHeaderLen = 3 + 4*8 + 8 + 8

func encodeYUVHeader(buf []byte, f liveengine.YUVFrameInfo, seq uint64) {
	clear(buf[:yuvHeaderLen])
	if f.Format == "nv12" {
		buf[0] = 1
	}
	switch f.Matrix {
	case "bt601":
		buf[1] = 1
	case "bt2020":
		buf[1] = 2
	}
	if f.FullRange {
		buf[2] = 1
	}
	off := 3
	putU32 := func(v int) {
		binary.LittleEndian.PutUint32(buf[off:], uint32(v))
		off += 4
	}
	putU32(f.Width)
	putU32(f.Height)
	putU32(f.YStride)
	putU32(f.UStride)
	putU32(f.VStride)
	binary.LittleEndian.PutUint64(buf[off:], uint64(f.PTSUs))
	off += 8
	putU32(f.YLen)
	putU32(f.ULen)
	putU32(f.VLen)
	binary.LittleEndian.PutUint64(buf[off:], seq)
}

func (iw *ipcWriter) sendYUVInfo(info liveengine.YUVFrameInfo, pixels []byte, seq uint64) error {
	var buf [yuvHeaderLen]byte
	encodeYUVHeader(buf[:], info, seq)
	total := info.YLen + info.ULen + info.VLen
	if total < 0 || total > len(pixels) {
		return errors.New("truncated YUV buffer")
	}
	return iw.send(msgYUVFrame, buf[:], pixels[:total])
}

func (iw *ipcWriter) sendTexture(info liveengine.YUVFrameInfo, seq uint64) error {
	var buf [32]byte
	binary.LittleEndian.PutUint64(buf[:], seq)
	binary.LittleEndian.PutUint64(buf[8:], info.SharedID)
	binary.LittleEndian.PutUint64(buf[16:], info.SharedHandle)
	binary.LittleEndian.PutUint32(buf[24:], uint32(info.Width))
	binary.LittleEndian.PutUint32(buf[28:], uint32(info.Height))
	return iw.send(msgSharedTexture, buf[:])
}

type Frame struct {
	Shared         *native.SharedTexture
	seq            uint64
	Format, Matrix string
	Width, Height  int
	Planes         [3][]byte
	Strides        [3]int
	FullRange      bool
	PTSUs          int64
}

func decodeYUVPayload(buf []byte) (*Frame, error) {
	if len(buf) < yuvHeaderLen {
		return nil, io.ErrUnexpectedEOF
	}
	return decodeYUV(buf[:yuvHeaderLen], buf[yuvHeaderLen:], true)
}

func decodeYUV(buf, pixels []byte, exact bool) (*Frame, error) {
	format := "i420"
	if buf[0] == 1 {
		format = "nv12"
	}
	matrix := "bt709"
	switch buf[1] {
	case 1:
		matrix = "bt601"
	case 2:
		matrix = "bt2020"
	}
	fullRange := buf[2] != 0
	off := 3
	getU32 := func() int {
		v := int(binary.LittleEndian.Uint32(buf[off:]))
		off += 4
		return v
	}
	w := getU32()
	h := getU32()
	yStride := getU32()
	uStride := getU32()
	vStride := getU32()
	ptsUs := int64(binary.LittleEndian.Uint64(buf[off:]))
	off += 8
	lenY := getU32()
	lenU := getU32()
	lenV := getU32()
	seq := binary.LittleEndian.Uint64(buf[off:])
	total := uint64(lenY) + uint64(lenU) + uint64(lenV)
	if buf[0] > 1 || buf[1] > 2 || buf[2] > 1 || w <= 0 || h <= 0 || w > 16384 || h > 16384 || total > uint64(len(pixels)) || exact && total != uint64(len(pixels)) {
		return nil, errors.New("invalid YUV payload")
	}
	cw, ch := (w+1)/2, (h+1)/2
	valid := func(stride, width, height, size int) bool { return stride >= width && stride <= size/height }
	if !valid(yStride, w, h, lenY) || format == "nv12" && (uStride%2 != 0 || !valid(uStride, 2*cw, ch, lenU) || lenV != 0) || format == "i420" && (!valid(uStride, cw, ch, lenU) || !valid(vStride, cw, ch, lenV)) {
		return nil, errors.New("invalid YUV plane size")
	}
	y := pixels[:lenY:lenY]
	u := pixels[lenY : lenY+lenU : lenY+lenU]
	v := pixels[lenY+lenU : total : total]
	return &Frame{
		seq:       seq,
		PTSUs:     ptsUs,
		Format:    format,
		Width:     w,
		Height:    h,
		Planes:    [3][]byte{y, u, v},
		Strides:   [3]int{yStride, uStride, vStride},
		Matrix:    matrix,
		FullRange: fullRange,
	}, nil
}

func (iw *ipcWriter) sendVideoPacket(trackIdx byte, keyframe bool, ptsUs int64, data []byte) error {
	var hdr [10]byte
	hdr[0] = trackIdx
	if keyframe {
		hdr[1] = 1
	}
	binary.LittleEndian.PutUint64(hdr[2:], uint64(ptsUs))
	return iw.send(msgEncodedVideo, hdr[:], data)
}

func decodeVideoPayload(buf []byte) (trackIdx byte, keyframe bool, ptsUs int64, data []byte, err error) {
	if len(buf) < 10 {
		return 0, false, 0, nil, io.ErrUnexpectedEOF
	}
	return buf[0], buf[1] != 0, int64(binary.LittleEndian.Uint64(buf[2:])), buf[10:], nil
}

func (iw *ipcWriter) sendAudioPacket(samples int, opus []byte) error {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(samples))
	return iw.send(msgEncodedAudio, hdr[:], opus)
}

func decodeAudioPayload(buf []byte) (samples int, opus []byte, err error) {
	if len(buf) < 4 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return int(binary.LittleEndian.Uint32(buf[0:])), buf[4:], nil
}

func (iw *ipcWriter) sendWatchPacket(f assembledFrame, hidden bool) error {
	kind := msgWatchPacket
	if hidden {
		kind = msgWatchHiddenPacket
	}
	var header [9]byte
	if f.keyframe {
		header[8] = 1
	}
	binary.LittleEndian.PutUint64(header[:], uint64(f.ptsUs))
	return iw.send(kind, header[:], f.data)
}

func decodeWatchPacketPayload(buf []byte) (assembledFrame, error) {
	if len(buf) < 10 {
		return assembledFrame{}, io.ErrUnexpectedEOF
	}
	return assembledFrame{ptsUs: int64(binary.LittleEndian.Uint64(buf)), keyframe: buf[8] != 0, data: buf[9:]}, nil
}

type probeReq struct {
	Group string `json:"group"`
}

type probeResp struct {
	Groups  []liveengine.HardwareGroup `json:"groups,omitempty"`
	Options CodecOptions               `json:"options"`
	Err     string                     `json:"err,omitempty"`
}

type listSourcesReq struct {
	Cameras    bool   `json:"cameras,omitempty"`
	ExcludePID uint32 `json:"exclude_pid"`
}

type listSourcesResp struct {
	Cameras []liveengine.CameraDevice `json:"cameras,omitempty"`
	Apps    []AudioApp                `json:"apps"`
	Err     string                    `json:"err,omitempty"`
}

type captureRequest struct {
	SourcePID  uint32 `json:"source_pid,omitempty"`
	Locale     string `json:"locale,omitempty"`
	CapKind    string `json:"cap_kind"`
	Target     string `json:"target"`
	HasExtraFD bool   `json:"has_extra_fd"`
	One        bool   `json:"one"`
	MaxHeight  int    `json:"max_height"`
	FPS        int    `json:"fps"`
}

type publishStartReq struct {
	Viewers          [2]int   `json:"viewers"`
	Settings         Settings `json:"settings"`
	Encoders         []string `json:"encoders"`
	FallbackEncoders []string `json:"fallback_encoders"`
	CapKind          string   `json:"cap_kind"`
	SourcePID        uint32   `json:"source_pid,omitempty"`
	Locale           string   `json:"locale,omitempty"`
	Target           string   `json:"target"`
	HasExtraFD       bool     `json:"has_extra_fd"`
	PreviewFD        uintptr  `json:"preview_fd"`
	PreviewShm       string   `json:"preview_shm,omitempty"`
	Audio            AudioMix `json:"audio"`
	ExcludePID       uint32   `json:"exclude_pid"`
}

func decodeTrackError(payload []byte) (int, error) {
	if len(payload) < 2 || payload[0] > 1 {
		return -1, errors.New("invalid encoder failure message")
	}
	return int(payload[0]), workerError(string(payload[1:]))
}

type publishReadyResp struct {
	BackendInfo string `json:"backend_info"`
	ColorInfo   string `json:"color_info"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
}

type publishStatus struct {
	Width    int       `json:"width"`
	Height   int       `json:"height"`
	Viewers  [2]int    `json:"viewers"`
	Encoders [2]string `json:"encoders"`
}

type publishUpdate struct {
	Settings Settings
	Audio    AudioMix
}

type publishCtrlReq struct {
	Resume        bool           `json:"resume,omitempty"`
	Update        *publishUpdate `json:"update,omitempty"`
	Viewers       *[2]int        `json:"viewers,omitempty"`
	ForceKeyframe *int           `json:"force_keyframe,omitempty"` // 0=primary, 1=h264 fallback
	PreviewPaused *bool          `json:"preview_paused,omitempty"`
}

type watchStartReq struct {
	Codec    string   `json:"codec"`
	Decoders []string `json:"decoders"`
	FrameShm string   `json:"frame_shm,omitempty"`
}
