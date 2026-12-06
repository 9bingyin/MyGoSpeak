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

		var voiceCtrl teamspeak.VoiceController
		engine, err := audioengine.NewEngine()
		if err != nil {
			log.Printf("audio engine unavailable (continuing without voice): %v", err)
		} else {
			voiceCtrl = voice.NewPipeline(engine)
		}

		session := teamspeak.NewSession(identities, voiceCtrl)

		var win *mygo.Window
		view := desktop.NewWindow(session, bookmarks, func(fn func()) {
			if win != nil {
				win.Update(fn)
			}
		})

		win = mygo.NewWindow(mygo.WindowOptions{
			Title:     "TeamSpeak Client",
			Width:     1120,
			Height:    720,
			MinWidth:  780,
			MinHeight: 520,
			Content:   ui.View(view.View),
		})

		mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
			view.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = session.Disconnect(ctx)
		})
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
