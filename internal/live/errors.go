package live

import (
	"errors"
	"strings"
)

var (
	ErrNoPreview         = errors.New("unable to produce a preview frame")
	ErrNoCapture         = errors.New("capture produced no frames")
	ErrCameraTimeout     = errors.New("camera frame deadline exceeded")
	ErrDecoderStalled    = errors.New("video decoder stalled")
	ErrNoVideoEncoder    = errors.New("no usable video encoder")
	ErrKeyframeTimeout   = errors.New("keyframe deadline exceeded")
	ErrPortalClosed      = errors.New("screen sharing session closed")
	ErrPickerClosed      = errors.New("desktop portal picker closed")
	ErrNoShareSource     = errors.New("desktop portal returned no capture source")
	ErrScreenInstead     = errors.New("desktop portal returned a screen instead of a window")
	ErrWrongSource       = errors.New("desktop portal returned an unexpected source type")
	ErrCameraPermission  = errors.New("camera permission is required")
	ErrMacVersion        = errors.New("screen capture requires a newer macOS version")
	ErrMacPermission     = errors.New("screen recording permission is required")
	ErrMacCapture        = errors.New("ScreenCaptureKit capture is unavailable")
	ErrUnknownFormat     = errors.New("unknown video codec")
	ErrWorkerTimeout     = errors.New("media worker startup timed out")
	ErrNoCaptureStatus   = errors.New("media worker stopped reporting capture status")
	ErrVideoTimeout      = errors.New("no incoming video packets")
	ErrP2pFailed         = errors.New("P2P connection failed")
	ErrSdpTimeout        = errors.New("SDP negotiation timed out")
	ErrP2pTimeout        = errors.New("P2P connection timed out")
	ErrNoDecoder         = errors.New("no usable video decoder")
	ErrNoCompatibleVideo = errors.New("offer has no compatible video track")
)

type CodecError struct {
	Codec   string
	Decoder bool
}

const noDecoderPrefix = "no video decoder for codec: "

func (e *CodecError) Error() string {
	if e.Decoder {
		return noDecoderPrefix + e.Codec
	}
	return "no video encoder for codec: " + e.Codec
}

func workerError(message string) error {
	for _, err := range [...]error{ErrNoPreview, ErrNoCapture, ErrCameraTimeout, ErrDecoderStalled, ErrNoVideoEncoder, ErrKeyframeTimeout, ErrMacCapture} {
		if message == err.Error() {
			return err
		}
	}
	if codec, ok := strings.CutPrefix(message, noDecoderPrefix); ok {
		return &CodecError{Codec: codec, Decoder: true}
	}
	return errors.New(message)
}
