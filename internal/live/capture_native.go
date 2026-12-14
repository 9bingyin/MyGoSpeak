//go:build !darwin

package live

import "mygospeak/internal/liveengine"

func platformCapture(eng liveengine.Engine, cfg liveengine.CaptureConfig) (liveengine.VideoCapture, error) {
	return eng.OpenCapture(cfg)
}
