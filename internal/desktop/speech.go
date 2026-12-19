package desktop

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"

	"github.com/egoist/mygo/i18n"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/storage"
	"mygospeak/locales"
)

type speechRequest struct {
	id, text string
	volume   float64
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
	_, tag, _ := locales.Catalog.Message(i18n.Locale(), "spokenNotification")
	language, _, _ := strings.Cut(tag, "-")
	if preview || importantSound(id) || fx.speechLanguage != language {
		fx.stopSpeech()
	}
	if fx.speech == nil {
		ctx, cancel := context.WithCancel(w.ctx)
		// Keep only a short burst of channel changes; overflow uses the sound effect.
		requests := make(chan speechRequest, 3)
		fx.cancelSpeech, fx.speech, fx.speechLanguage = cancel, requests, language
		if fx.speechSlot == nil {
			fx.speechSlot = make(chan struct{}, 1)
		}
		slot := fx.speechSlot
		go func() {
			// Wait for the previous voice to close, unless a newer preview replaces us.
			select {
			case <-ctx.Done():
				return
			case slot <- struct{}{}:
				defer func() { <-slot }()
			}
			runSpeech(ctx, requests, language, audioengine.NewSpeech, func(id string, err error) {
				w.dispatch(func() {
					if ctx.Err() == nil {
						w.notifyFailure("", locales.SpeechFailed(), err)
						if fx.allowed(id) {
							fx.play(id)
						}
					}
				})
			})
		}()
	}
	select {
	case fx.speech <- speechRequest{id, text, volume / storage.MaxSoundVolume}:
	default:
		if fx.allowed(id) {
			fx.play(id)
		}
	}
}

func runSpeech(ctx context.Context, requests <-chan speechRequest, language string, open func() (audioengine.Speech, error), fallback func(string, error)) {
	var voice audioengine.Speech
	var closeVoice func() error
	defer func() {
		if voice != nil {
			if err := closeVoice(); err != nil {
				log.Printf("close speech: %v", err)
			}
		}
	}()
	speak := func(req speechRequest) error {
		if voice == nil {
			v, err := open()
			if err != nil {
				return err
			}
			voice = v
			// Close interrupts Speak. Wait for the same close before starting a new run.
			closeOnce := sync.OnceValue(v.Close)
			stop := context.AfterFunc(ctx, func() { _ = closeOnce() })
			closeVoice = func() error {
				stop()
				return closeOnce()
			}
			if err := v.SetLanguage(language); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return voice.Speak(req.text, req.volume)
	}

	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case req, ok := <-requests:
			if !ok || ctx.Err() != nil {
				return
			}
			err := speak(req)
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, context.Canceled) {
				continue
			}
			if err == nil {
				failed = false
				continue
			}
			if voice != nil {
				if cleanup := closeVoice(); cleanup != nil {
					err = errors.Join(err, cleanup)
				}
				voice = nil
			}
			if ctx.Err() != nil {
				return
			}
			if failed {
				err = nil
			}
			failed = true
			fallback(req.id, err)
		}
	}
}
