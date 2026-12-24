package desktop

import (
	"strings"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/hotkey"
	"mygospeak/internal/live"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

var errorLabels = map[error]func() string{
	hotkey.ErrCanceled:            locales.PttCanceled,
	hotkey.ErrSessionClosed:       locales.PttClosed,
	hotkey.ErrUnsupported:         locales.PttUnavailable,
	hotkey.ErrPermission:          locales.PttPermission,
	hotkey.ErrUnbound:             locales.PttUnbound,
	live.ErrNoPreview:             locales.NoPreview,
	live.ErrNoCapture:             locales.NoCapture,
	live.ErrCameraTimeout:         locales.CameraTimeout,
	live.ErrDecoderStalled:        locales.DecoderStalled,
	live.ErrNoVideoEncoder:        locales.NoVideoEncoder,
	live.ErrKeyframeTimeout:       locales.KeyframeTimeout,
	live.ErrPortalClosed:          locales.StreamPermissionEnded,
	live.ErrPickerClosed:          locales.PickerClosed,
	live.ErrNoShareSource:         locales.NoShareSource,
	live.ErrScreenInstead:         locales.ScreenInstead,
	live.ErrWrongSource:           locales.WrongSource,
	live.ErrCameraPermission:      locales.CameraPermission,
	live.ErrMacVersion:            locales.MacVersion,
	live.ErrMacPermission:         locales.MacPermission,
	live.ErrMacCapture:            locales.MacCapture,
	live.ErrUnknownFormat:         locales.UnknownFormat,
	live.ErrWorkerTimeout:         locales.WorkerTimeout,
	live.ErrNoCaptureStatus:       locales.NoCaptureStatus,
	live.ErrP2pFailed:             locales.P2pFailed,
	live.ErrSdpTimeout:            locales.SdpTimeout,
	live.ErrVideoTimeout:          locales.StreamVideoTimeout,
	live.ErrP2pTimeout:            locales.P2pTimeout,
	live.ErrNoDecoder:             locales.NoDecoder,
	live.ErrNoCompatibleVideo:     locales.NoCompatibleVideo,
	teamspeak.ErrEmptyAddress:     locales.AddressRequired,
	teamspeak.ErrEmptyNickname:    locales.NicknameRequired,
	teamspeak.ErrNoPrivateTarget:  locales.TargetRequired,
	teamspeak.ErrStaleSession:     locales.SessionChanged,
	teamspeak.ErrNoPreviousConn:   locales.NoPreviousConnection,
	teamspeak.ErrIdentityMissing:  locales.IdentityMissing,
	teamspeak.ErrMemberGone:       locales.MemberGone,
	teamspeak.ErrCannotTargetSelf: locales.CannotTargetSelf,
	teamspeak.ErrBadImageSize:     locales.BadImageSize,
	audioengine.ErrNoAudioDevice:  locales.NoAudioDevice,
	storage.ErrBadProfile:         locales.BadProfile,
	storage.ErrNoKeychain:         locales.NoKeychain,
	storage.ErrNoLocalIdentity:    locales.NoLocalIdentity,
	storage.ErrProfileNotLoaded:   locales.ProfileNotLoaded,
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		parts := make([]string, 0, len(causes))
		translated := false
		for _, cause := range causes {
			text := errorText(cause)
			parts = append(parts, text)
			translated = translated || text != cause.Error()
		}
		if translated {
			return strings.Join(parts, "\n")
		}
	}
	if codec, ok := err.(*live.CodecError); ok {
		if codec.Decoder {
			return locales.NoVideoDecoder(codec.Codec)
		}
		return locales.NoEncoder(codec.Codec)
	}
	for sentinel, label := range errorLabels {
		if err == sentinel {
			return label()
		}
	}
	return err.Error()
}
