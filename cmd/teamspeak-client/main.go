package main

import (
	"context"
	"log"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/desktop"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
	"teamspeak-client/internal/voice"
)

func main() {
	mygo.App.WhenReady(func() {
		dataDir, err := mygo.App.Path(mygo.PathUserData)
		if err != nil {
			log.Fatalf("resolve user data path: %v", err)
		}

		bookmarks := storage.NewBookmarkStore(dataDir)
		identities := storage.NewIdentityStore(dataDir)
		audioStore := storage.NewAudioSettingsStore(dataDir)

		var voiceCtrl teamspeak.VoiceController
		var audioPipeline *voice.Pipeline
		engine, err := audioengine.NewEngine()
		if err != nil {
			log.Printf("audio engine unavailable (continuing without voice): %v", err)
		} else {
			audioPipeline = voice.NewPipeline(engine)
			if savedAudio, loadErr := audioStore.Load(); loadErr != nil {
				log.Printf("load audio settings: %v", loadErr)
			} else if applyErr := audioPipeline.ApplySettings(savedAudio); applyErr != nil {
				log.Printf("apply saved audio settings: %v", applyErr)
			}
			voiceCtrl = audioPipeline
		}

		session := teamspeak.NewSession(identities, voiceCtrl)

		var win *mygo.Window
		view := desktop.NewWindow(session, bookmarks, func(fn func()) {
			if win != nil {
				win.Update(fn)
			}
		})
		if audioPipeline != nil {
			view.SetAudioControls(audioPipeline, audioStore)
		}

		win = mygo.NewWindow(mygo.WindowOptions{
			Title:     "TeamSpeak",
			StateKey:  "main",
			Width:     1200,
			Height:    780,
			MinWidth:  800,
			MinHeight: 540,
			Content:   ui.View(view.View),
		})

		mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
			view.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = session.Disconnect(ctx)
			if audioPipeline != nil {
				_ = audioPipeline.Close()
			}
		})
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
