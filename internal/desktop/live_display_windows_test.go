package desktop

import (
	"testing"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/live"
)

func TestSharedPictureChangesWithoutPostingTextureWatchers(t *testing.T) {
	// No renderer opens the handle: exercise MyGo's image version and watchers.
	f := &live.Frame{Shared: native.ShareTexture(1), Width: 1280, Height: 720}
	var pic livePicture
	pic.update(f)
	tex := pic.src.(*native.Texture)
	img := tex.Frame(t, func() { t.Error("unexpected second repaint path") })
	before := img.Version()
	pic.update(f)
	if pic.src != tex || img.Version() == before {
		t.Fatal("in-place texture update did not invalidate the displayed image")
	}
}
