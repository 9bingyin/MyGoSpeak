package desktop

import (
	"context"
	"strings"
	"time"

	"github.com/egoist/mygo/i18n"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/locales"
)

type speechRequest struct {
	id, text, language string
	volume             float64
	preview            bool
}

func (fx *soundEffects) stopSpeech() {
	if fx.cancelSpeech != nil {
		fx.cancelSpeech()
		fx.cancelSpeech = nil
		fx.speech = nil
	}
}

func (w *Window) speakSound(id, text string, preview bool) {
	fx := &w.sounds
	volume := fx.volume.Peek()
	if volume == 0 {
		return
	}
	if fx.speech == nil {
		ctx, cancel := context.WithCancel(w.ctx)
		fx.cancelSpeech = cancel
		fx.speech = make(chan speechRequest, 8)
		go w.runSpeech(ctx, fx.speech)
	}
	_, tag, _ := locales.Catalog.Message(i18n.Locale(), "spokenNotification")
	language, _, _ := strings.Cut(tag, "-")
	select {
	case fx.speech <- speechRequest{id, text, language, volume / 150, preview}:
	default:
		fx.notify(id)
	}
}

func (w *Window) runSpeech(ctx context.Context, requests <-chan speechRequest) {
	var voice audioengine.Speech
	var language string
	closeVoice := func() {
		if voice != nil {
			w.notifyError(locales.SpeechFailed(), voice.Close())
			voice = nil
			language = ""
		}
	}
	defer closeVoice()
	speak := func(req speechRequest) error {
		if voice == nil {
			var err error
			voice, err = audioengine.NewSpeech()
			if err != nil {
				return err
			}
		}
		if language != req.language {
			if err := voice.SetLanguage(req.language); err != nil {
				return err
			}
			language = req.language
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return voice.Speak(req.text, req.volume, req.preview)
	}
	var idle <-chan time.Time
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-idle:
			// Speech Dispatcher polls its socket even when nothing is playing.
			closeVoice()
			idle = nil
		case req := <-requests:
			if ctx.Err() != nil {
				return
			}
			err := speak(req)
			if err == nil {
				idle = time.After(time.Minute)
				failed = false
				continue
			}
			closeVoice()
			showError := !failed || req.preview
			failed = true
			w.dispatch(func() {
				if ctx.Err() != nil {
					return
				}
				if showError {
					w.notifyError(locales.SpeechFailed(), err)
				}
				w.sounds.notify(req.id)
			})
		}
	}
}
