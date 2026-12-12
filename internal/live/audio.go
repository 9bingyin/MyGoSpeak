package live

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"teamspeak-client/internal/audioengine"
)

type AudioProvider interface {
	OpenBroadcastAudio([]string, []float64) (audioengine.BroadcastAudio, error)
}

type AudioMix struct {
	Provider AudioProvider
	IDs      []string
	Gains    []float64
	System   bool
	Volume   float64
}

func (mix AudioMix) open(kbps int) (*pipeline, audioengine.BroadcastAudio, error) {
	if !mix.System && len(mix.IDs) == 0 {
		return nil, nil, nil
	}
	input := "appsrc name=input is-live=true format=time caps=audio/x-raw,format=F32LE,rate=48000,channels=2,layout=interleaved"
	if mix.System {
		if runtime.GOOS != "windows" {
			return nil, nil, errors.New("当前平台需要指定音频应用")
		}
		input = fmt.Sprintf("wasapi2src loopback=true loopback-mode=exclude-process-tree loopback-target-pid=%d", os.Getpid())
	} else if mix.Provider == nil {
		return nil, nil, errors.New("应用音频不可用")
	}
	// Derive Opus timestamps from the sample count, independent of ReadPCM scheduling.
	p, err := startPipeline(input + fmt.Sprintf(" ! audioconvert ! audioresample ! volume volume=%f ! audio/x-raw,rate=48000,channels=2 ! opusenc bitrate=%d frame-size=20 perfect-timestamp=true ! rtpopuspay mtu=1200", mix.Volume, kbps*1000) + packetSink)
	if err != nil || mix.System {
		return p, nil, err
	}
	tap, err := mix.Provider.OpenBroadcastAudio(mix.IDs, mix.Gains)
	if err != nil {
		p.close()
		return nil, nil, err
	}
	return p, tap, nil
}
