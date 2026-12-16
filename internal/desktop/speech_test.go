package desktop

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/teamspeak"
)

type testSpeech struct {
	language string
	speak    func(string) error
	close    func() error
}

func (v *testSpeech) SetLanguage(language string) error {
	v.language = language
	return nil
}

func (v *testSpeech) Speak(text string, _ float64) error { return v.speak(text) }
func (v *testSpeech) Close() error                       { return v.close() }

func TestSpeechPreviewReplacesFullQueue(t *testing.T) {
	w, _, _ := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	fx := &w.sounds
	// Keep the native backend busy until the preview has been replaced.
	fx.speechSlot = make(chan struct{}, 1)
	fx.speechSlot <- struct{}{}
	defer fx.stopSpeech()
	var sounds []string
	fx.play = func(id string) { sounds = append(sounds, id) }
	w.speakSound("user_join", "first", false)
	for range 2 {
		w.speakSound("user_join", "queued", false)
	}
	w.speakSound("user_leave", "overflow", false)
	w.speakSound("user_join", "old preview", true)
	w.speakSound("user_join", "latest preview", true)
	if !slices.Equal(sounds, []string{"user_leave"}) || len(fx.speech) != 1 {
		t.Fatalf("sounds=%v queued=%d", sounds, len(fx.speech))
	}
	if req := <-fx.speech; req.text != "latest preview" {
		t.Fatalf("queued %q", req.text)
	}
}

func TestSpeechFailureBelongsToItsRequest(t *testing.T) {
	playback, cleanup := errors.New("playback"), errors.New("cleanup")
	requests := make(chan speechRequest, 2)
	requests <- speechRequest{id: "a", text: "first"}
	requests <- speechRequest{id: "b", text: "second"}
	close(requests)
	var spoken []string
	var opens, closes, reports int
	runSpeech(t.Context(), requests, "zh", func() (audioengine.Speech, error) {
		opens++
		v := &testSpeech{}
		v.speak = func(text string) error {
			spoken = append(spoken, v.language+":"+text)
			if text == "first" {
				return playback
			}
			return nil
		}
		v.close = func() error {
			closes++
			if closes == 1 {
				return cleanup
			}
			return nil
		}
		return v, nil
	}, func(id string, err error) {
		reports++
		if id != "a" || !errors.Is(err, playback) || !errors.Is(err, cleanup) {
			t.Errorf("fallback: %s, %v", id, err)
		}
	})
	if reports != 1 || opens != 2 || closes != 2 || !slices.Equal(spoken, []string{"zh:first", "zh:second"}) {
		t.Fatalf("reports=%d opens=%d closes=%d spoken=%v", reports, opens, closes, spoken)
	}
}

func TestSpeechCancelInterruptsOnlyActiveRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requests := make(chan speechRequest, 1)
		stopped := make(chan struct{})
		var spoken []string
		go runSpeech(ctx, requests, "en", func() (audioengine.Speech, error) {
			return &testSpeech{
				speak: func(text string) error {
					spoken = append(spoken, text)
					<-stopped
					return context.Canceled
				},
				close: func() error {
					close(stopped)
					return errors.New("cleanup")
				},
			}, nil
		}, func(id string, err error) { t.Errorf("stale fallback: %s, %v", id, err) })
		requests <- speechRequest{text: "first"}
		requests <- speechRequest{text: "queued"}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if len(requests) != 1 || !slices.Equal(spoken, []string{"first"}) {
			t.Fatalf("queued=%d spoken=%v", len(requests), spoken)
		}
		cancel()
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("active speech was not interrupted")
		}
		if len(requests) != 1 {
			t.Fatal("consumed a queued notification after cancellation")
		}
	})
}
