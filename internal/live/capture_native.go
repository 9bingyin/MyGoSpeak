//go:build !darwin

package live

import "teamspeak-client/internal/liveengine"

func platformCapture(eng liveengine.Engine, cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	return eng.OpenCapture(cfg)
}
