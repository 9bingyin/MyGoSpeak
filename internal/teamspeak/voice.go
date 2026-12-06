package teamspeak

import (
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
)

// VoiceController bridges UI mute/deafen controls and live TeamSpeak sessions
// with the real-time audio capture/playback pipeline.
type VoiceController interface {
	SetMicrophoneMuted(muted bool)
	SetSpeakerMuted(muted bool)
	AttachClient(cli *tsclient.Client)
	DetachClient()
	SetCallbacks(onSpeaking func(map[ts.ClientID]bool), onError func(error))
}

type noopVoiceController struct{}

func (noopVoiceController) SetMicrophoneMuted(bool)                              {}
func (noopVoiceController) SetSpeakerMuted(bool)                                 {}
func (noopVoiceController) AttachClient(*tsclient.Client)                        {}
func (noopVoiceController) DetachClient()                                        {}
func (noopVoiceController) SetCallbacks(func(map[ts.ClientID]bool), func(error)) {}
