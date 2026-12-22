package desktop

import (
	"context"
	"fmt"
	"math"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/locales"
)

var viewerControls = s.Of(
	s.Background(colorUserDockBg), s.BorderWidth(1), s.BorderColor(colorUserDockBorder),
	s.Shadow(s.BoxShadow{Y: 2, Blur: 10, Color: s.RGBA(0, 0, 0, 0.16)}),
)

func (w *Window) renderImageViewer() {
	ui.DialogFor(w.zoomImage, func(photo *chatImage, panel ui.Element) {
		expanded := ui.NewSignal(false)
		panel.Label(locales.ImagePreview()).Style(
			s.Width(s.Percent(86)), s.Height(s.Percent(84)), s.MaxWidth(s.Fill), s.MinWidth(0),
			s.When(expanded.Get, s.Width(s.Fill), s.Height(s.Fill)),
			s.Padding(0), s.Gap(0), s.Radius(9), s.Overflow(s.Clip),
			s.Background(colorElevatedBg), s.BorderWidth(1), s.BorderColor(colorUserDockBorder),
		)
		ui.Errored(func(err error, retry func()) {
			ui.Column().Style(s.Grow(1), s.Align(s.Center), s.Justify(s.Center), s.Gap(10)).Children(func() {
				ui.Text(locales.DecodeImageFailed())
				ui.Text(err.Error()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
				ui.Button(locales.Reload()).OnClick(retry)
			})
		}, func() { w.renderZoomableImage(photo, expanded) })
		ui.Row().Style(
			s.Height(26), s.NoShrink(true), s.Align(s.Center), s.Padding(0, 10),
			s.Background(colorContentBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colorHairline),
		).Children(func() {
			ui.Text(photo.name).Style(s.SingleLine(true), s.MinWidth(0), s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
		viewerButton(locales.ClosePreview(), iconClose, func() { w.zoomImage.Set(nil) }).MaterialFunc(w.buttonGlass).Style(
			s.Position(s.Absolute), s.Top(5), s.Right(5), viewerControls,
		)
	})
}

func viewerAction(label string, click func()) ui.Element {
	return ui.ButtonBase().Label(label).Tooltip(label).OnClick(click).Style(
		s.Width(30), s.Height(30), s.Radius(5), s.Align(s.Center), s.Justify(s.Center),
		s.Hover(s.Background(colorElevatedHover)), s.Pressed(s.Background(colorSidebarBg)),
	)
}

func viewerButton(label string, icon *ui.SVG, click func()) ui.Element {
	return viewerAction(label, click).Children(func() { ui.Icon(icon).Style(s.FontSize(16), s.TextColor(s.Palette.Text)) })
}

// Offsets are relative to the viewport center. A zero scale follows the available space.
type imageView struct{ scale, x, y float32 }

func (w *Window) renderZoomableImage(photo *chatImage, expanded *ui.Signal[bool]) {
	width, height := float32(photo.size.X), float32(photo.size.Y)
	stage := ui.Box().Label(locales.ImageCanvas()).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Overflow(s.Clip))
	size := stage.Size()
	view := ui.NewSignal(imageView{})
	fit := ui.NewMemo(func() float32 {
		box := size.Get()
		return min(1, max(1, box.Width-48)/width, max(1, box.Height-96)/height)
	})
	visible := ui.NewMemo(func() imageView {
		box, v := size.Get(), view.Get()
		if v.scale == 0 {
			v.scale = fit.Get()
		}
		mx, my := max(0, (width*v.scale-box.Width)/2), max(0, (height*v.scale-box.Height)/2)
		v.x = max(-mx, min(mx, v.x))
		v.y = max(-my, min(my, v.y))
		return v
	})
	zoom := func(scale, x, y float32) {
		v := visible.Peek()
		scale = max(min(0.1, fit.Peek()), min(8, scale))
		ratio := scale / v.scale
		view.Set(imageView{scale, x + (v.x-x)*ratio, y + (v.y-y)*ratio})
	}
	zoomAt := func(factor, x, y float32) {
		box := size.Peek()
		zoom(visible.Peek().scale*factor, x-box.Width/2, y-box.Height/2)
	}
	stage.Style(s.When(func() bool {
		box, v := size.Get(), visible.Get()
		return width*v.scale > box.Width || height*v.scale > box.Height
	}, s.Cursor(s.CursorGrab), s.Pressed(s.Cursor(s.CursorGrabbing))))
	stage.OnScroll(func(ev ui.ScrollEvent) bool {
		if ev.DY == 0 {
			return true
		}
		steps := -float64(ev.DY) / 50
		if !ev.Precise {
			steps = math.Copysign(1, steps)
		}
		zoomAt(float32(math.Pow(1.2, steps)), ev.X, ev.Y)
		return true
	})
	stage.OnPinch(func(p ui.Pinch) { zoomAt(p.Scale, p.X, p.Y) })
	var last ui.Point
	stage.OnPointer(func(ev ui.PointerEvent) {
		if ev.Button != 0 {
			return
		}
		switch ev.Kind {
		case ui.PointerPress:
			last = ev.Window
			if ev.Clicks == 2 {
				if view.Peek().scale != 0 {
					view.Set(imageView{})
				} else {
					zoomAt(max(2, 1/fit.Peek()), ev.X, ev.Y)
				}
			}
		case ui.PointerMove:
			if view.Peek().scale != 0 {
				v := visible.Peek()
				v.x += ev.Window.X - last.X
				v.y += ev.Window.Y - last.Y
				view.Set(v)
			}
			last = ev.Window
		}
	})
	stage.Children(func() {
		source := func() ui.ImageSource { return photo.thumbnail }
		if photo.hasOriginal() {
			longest := max(photo.size.X, photo.size.Y)
			c := ui.Current()
			bitmap := ui.NewAsync(func() int {
				// Bucket physical pixels so zooming doesn't decode on every step.
				const step = 1536
				pixels := float32(longest) * visible.Get().scale * c.Scale().Get() * c.Zoom()
				return min(longest, step*int(math.Ceil(float64(pixels)/step)))
			}, func(ctx context.Context, side int) (*ui.Bitmap, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				raw, err := photo.readOriginal()
				if err != nil {
					return nil, err
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return ui.DecodeBitmapScaled(raw, side)
			})
			shown := ui.NewSignal[ui.ImageSource](photo.thumbnail)
			ui.Watch(bitmap.Get, func(next, _ *ui.Bitmap) {
				if next != nil {
					shown.Set(next)
				}
			})
			source = shown.Get
		}
		ui.Image(source).Fit(ui.Contain).Label(locales.OriginalImage()).Style(s.Position(s.Absolute), s.Dynamic(func() s.Attr {
			box, v := size.Get(), visible.Get()
			w, h := width*v.scale, height*v.scale
			return s.Of(s.Width(w), s.Height(h), s.Left((box.Width-w)/2+v.x), s.Top((box.Height-h)/2+v.y))
		}))
	})
	ui.Row().MaterialFunc(w.panelGlass).Style(s.Position(s.Absolute), s.Bottom(34), s.Right(8), s.Padding(2), s.Align(s.Center), s.Radius(7), viewerControls).Children(func() {
		viewerButton(locales.ZoomIn(), iconPlus, func() { zoom(visible.Peek().scale*1.2, 0, 0) })
		viewerButton(locales.ZoomOut(), iconMinus, func() { zoom(visible.Peek().scale/1.2, 0, 0) })
		viewerAction(locales.ActualSize(), func() { view.Set(imageView{scale: 1}) }).Style(s.Width(54)).Children(func() {
			ui.Text(func() string { return fmt.Sprintf("%.0f%%", visible.Get().scale*100) }).Style(s.FontSize(12), s.FontFeatures("tnum"), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
		})
		viewerButton(locales.FitWindow(), iconReset, func() { view.Set(imageView{}) })
		ui.DynamicOn(expanded.Get, func(full bool) {
			if full {
				viewerButton(locales.RestoreWindow(), iconContract, func() { expanded.Set(false) })
			} else {
				viewerButton(locales.MaximizePreview(), iconExpand, func() { expanded.Set(true) })
			}
		})
	})
}
