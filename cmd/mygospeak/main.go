package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/updater"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/desktop"
	"mygospeak/internal/live"
	"mygospeak/internal/netproxy"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/internal/voice"
)

type keychain struct{ mygo.SecretsModule }

func (k keychain) Set(key string, value []byte) error {
	return k.SecretsModule.Set(key, value)
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == live.MediaWorkerArg {
		live.RunMediaWorker()
		return
	}

	appDirName := "mygospeak"
	if mygo.IsDev() {
		appDirName = "mygospeak-dev"
	}
	dirs, err := storage.ResolveAppDirs(appDirName)
	if err != nil {
		log.Fatalf("resolve XDG paths: %v", err)
	}
	logsDir := filepath.Join(dirs.State, "logs")
	for _, dir := range []string{dirs.Config, dirs.Data, dirs.State, dirs.Cache, logsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Fatalf("create XDG directory %s: %v", dir, err)
		}
	}
	images, err := openImageCache(dirs.Cache)
	if err != nil {
		log.Printf("chat image cache disabled: %v", err)
	}
	mygo.App.SetPath(mygo.PathUserData, dirs.State)
	mygo.App.SetPath(mygo.PathCache, dirs.Cache)
	mygo.App.SetPath(mygo.PathLogs, logsDir)
	netimage.SetClient(&http.Client{Transport: netproxy.Default().Transport(), Timeout: 30 * time.Second})
	updater.SetHTTPClient(&http.Client{Transport: netproxy.Default().Transport()})

	mygo.App.WhenReady(func() {
		secrets := keychain{mygo.Secrets}
		profiles := storage.NewProfileStoreWithDirs(dirs, secrets)
		configStore := storage.NewConfigStore(dirs.ConfigPath())
		stateStore := storage.NewStateStore(dirs.State)

		cfg, cfgErr := configStore.Load()
		if cfgErr != nil {
			log.Printf("load config: %v", cfgErr)
		} else if cfg.Language == storage.LanguageSystem {
			mygo.App.SetLocale("")
		} else {
			mygo.App.SetLocale(cfg.Language)
		}

		var voiceCtrl teamspeak.VoiceController
		var audioPipeline *voice.Pipeline
		engine, err := audioengine.NewEngine()
		if err != nil {
			log.Printf("audio engine unavailable (continuing without voice): %v", err)
		} else {
			audioPipeline = voice.NewPipeline(engine, stateStore)
			if cfgErr == nil {
				if applyErr := audioPipeline.ApplySettings(cfg.Audio); applyErr != nil {
					log.Printf("apply saved audio settings: %v", applyErr)
				}
			}
			voiceCtrl = audioPipeline
		}

		session := teamspeak.NewSession(voiceCtrl)

		var win *mygo.Window
		view := desktop.NewWindow(session, desktop.Stores{
			Profiles:     profiles,
			Config:       configStore,
			State:        stateStore,
			Secrets:      secrets,
			Dirs:         dirs,
			LogsDir:      logsDir,
			ChatImageDir: images.dir,
		}, func(fn func()) {
			if win != nil {
				win.Update(fn)
			}
		})
		if audioPipeline != nil {
			view.SetAudioControls(audioPipeline)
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
		view.StartUpdates()
		view.RestoreAccount()

		mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
			view.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := session.Disconnect(ctx); err != nil {
				log.Printf("disconnect: %v", err)
			}
			if audioPipeline != nil {
				if err := audioPipeline.Close(); err != nil {
					log.Printf("close audio: %v", err)
				}
			}
		})
	})

	err = mygo.App.Run()
	images.close()
	if err != nil {
		log.Fatal(err)
	}
}
