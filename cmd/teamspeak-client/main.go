package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/desktop"
	"teamspeak-client/internal/live"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
	"teamspeak-client/internal/voice"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == live.MediaWorkerArg {
		live.RunMediaWorker()
		return
	}

	configDir, err := mygo.App.Path(mygo.PathAppData)
	if err != nil {
		log.Fatalf("resolve user data path: %v", err)
	}

	// Keep the existing profile and separate Dev directory across the rename.
	dataDir := filepath.Join(configDir, strings.Replace(mygo.App.Name(), desktop.AppName, "TeamSpeak Client", 1))
	mygo.App.SetPath(mygo.PathUserData, dataDir)

	mygo.App.WhenReady(func() {
		profiles := storage.NewProfileStore(dataDir, mygo.Secrets)
		audioStore := storage.NewAudioSettingsStore(dataDir)

		var voiceCtrl teamspeak.VoiceController
		var audioPipeline *voice.Pipeline
		engine, err := audioengine.NewEngine()
		if err != nil {
			log.Printf("audio engine unavailable (continuing without voice): %v", err)
		} else {
			audioPipeline = voice.NewPipeline(engine, audioStore)
			if savedAudio, loadErr := audioStore.Load(); loadErr != nil {
				log.Printf("load audio settings: %v", loadErr)
				audioStore = nil
			} else if applyErr := audioPipeline.ApplySettings(savedAudio); applyErr != nil {
				log.Printf("apply saved audio settings: %v", applyErr)
			}
			voiceCtrl = audioPipeline
		}

		session := teamspeak.NewSession(voiceCtrl)

		var win *mygo.Window
		view := desktop.NewWindow(session, profiles, func(fn func()) {
			if win != nil {
				win.Update(fn)
			}
		}, mygo.Secrets)
		if audioPipeline != nil {
			view.SetAudioControls(audioPipeline, audioStore)
		}

		opts := mygo.WindowOptions{
			Title:     desktop.AppName,
			StateKey:  "main",
			Width:     1200,
			Height:    780,
			MinWidth:  800,
			MinHeight: 540,
			// Windows can only switch materials on a window created with one.
			Vibrancy:    mygo.VibrancyGlass,
			Transparent: runtime.GOOS == "linux",
			Content:     ui.View(view.View),
		}
		if runtime.GOOS == "windows" {
			opts.TitleBarStyle = mygo.TitleBarHidden
			opts.TitleBarHeight = desktop.TopBarHeight
		}
		win = mygo.NewWindow(opts)
		view.RestoreAccount()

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
