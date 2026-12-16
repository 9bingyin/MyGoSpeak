package teamspeak

import (
	"context"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
)

// VoiceController bridges a live teamspeak-go client with the local audio pipeline.
type VoiceController interface {
	AttachClient(cli *tsclient.Client, speechLoss func(context.Context) (*float64, error))
	// DetachClient stops voice only if cli is still the attached client (or cli == nil).
	DetachClient(cli *tsclient.Client)
	SetMicrophoneMuted(muted bool)
	SetSpeakerMuted(muted bool)
	SetCallbacks(onSpeaking func(active map[ts.ClientID]bool), onError func(error))
}

type noopVoiceController struct{}

func (noopVoiceController) AttachClient(*tsclient.Client, func(context.Context) (*float64, error)) {}
func (noopVoiceController) DetachClient(*tsclient.Client)                                          {}
func (noopVoiceController) SetMicrophoneMuted(bool)                                                {}
func (noopVoiceController) SetSpeakerMuted(bool)                                                   {}
func (noopVoiceController) SetCallbacks(func(map[ts.ClientID]bool), func(error)) {
}
