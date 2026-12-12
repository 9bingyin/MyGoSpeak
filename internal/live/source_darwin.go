package live

import (
	"errors"

	"github.com/honeybbq/teamspeak-go/stream"
)

func Sources(kind stream.Source) ([]Source, error) {
	if err := load(); err != nil {
		return nil, err
	}
	if kind == stream.SourceCamera {
		return []Source{{Kind: kind, Name: "默认摄像头", input: "avfvideosrc"}}, nil
	}
	if kind == stream.SourceWindow {
		return nil, errors.New("当前 macOS 采集后端仅支持屏幕和摄像头")
	}
	return []Source{{Kind: kind, Name: "主屏幕", input: "avfvideosrc capture-screen=true capture-screen-cursor=true"}}, nil
}
