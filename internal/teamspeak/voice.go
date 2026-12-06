package teamspeak

// VoiceController bridges UI mute/deafen controls with the audio pipeline.
type VoiceController interface {
	SetMicrophoneMuted(muted bool)
	SetSpeakerMuted(muted bool)
}

type noopVoiceController struct{}

func (noopVoiceController) SetMicrophoneMuted(bool) {}
func (noopVoiceController) SetSpeakerMuted(bool)    {}
