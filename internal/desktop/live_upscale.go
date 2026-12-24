package desktop

import (
	"math"
	"sync"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/shader"
)

const (
	// AMD FSR 1.0 EASU (12-tap edge-adaptive directional Lanczos2 with local
	// min/max anti-ringing clamp). Reconstructs smooth diagonal edges and thin
	// text strokes when upscaling 720p/1080p video onto larger viewports.
	liveEASUShaderSource = `package main

func fetch(p vec2, hi vec2) vec3 {
	return image0At(clamp(p, vec2(0), hi) + 0.5).rgb
}

func fastLuma(c vec3) float {
	return 0.5*c.g + 0.25*(c.r+c.b)
}

func easuSet(dir vec2, length float, w float, lA float, lB float, lC float, lD float, lE float) (vec2, float) {
	dc := lD - lC
	cb := lC - lB
	lenX := max(abs(dc), abs(cb))
	if lenX > 1e-5 {
		lenX = 1.0 / lenX
	}
	dX := lD - lB
	dir.x += dX * w
	lenX = clamp(abs(dX)*lenX, 0.0, 1.0)
	length += lenX * lenX * w

	ec := lE - lC
	ca := lC - lA
	lenY := max(abs(ec), abs(ca))
	if lenY > 1e-5 {
		lenY = 1.0 / lenY
	}
	dY := lE - lA
	dir.y += dY * w
	lenY = clamp(abs(dY)*lenY, 0.0, 1.0)
	length += lenY * lenY * w
	return dir, length
}

func easuWeight(off vec2, dir vec2, lenXY vec2, lob float, clp float) float {
	vx := (off.x*dir.x + off.y*dir.y) * lenXY.x
	vy := (off.x*(-dir.y) + off.y*dir.x) * lenXY.y
	d2 := min(vx*vx+vy*vy, clp)
	wB := 0.4*d2 - 1.0
	wA := lob*d2 - 1.0
	wB = (25.0/16.0)*wB*wB - (25.0/16.0 - 1.0)
	return wB * wA * wA
}

func Fragment(dst vec4, pos vec2) vec4 {
	srcSize := image0Size()
	hi := srcSize - vec2(1.0)
	pp := (pos/rectSize())*srcSize - 0.5
	base := floor(pp)
	fp := pp - base

	cb := fetch(base+vec2(0, -1), hi)
	cc := fetch(base+vec2(1, -1), hi)
	ce := fetch(base+vec2(-1, 0), hi)
	cf := fetch(base+vec2(0, 0), hi)
	cg := fetch(base+vec2(1, 0), hi)
	ch := fetch(base+vec2(2, 0), hi)
	ci := fetch(base+vec2(-1, 1), hi)
	cj := fetch(base+vec2(0, 1), hi)
	ck := fetch(base+vec2(1, 1), hi)
	cl := fetch(base+vec2(2, 1), hi)
	cn := fetch(base+vec2(0, 2), hi)
	co := fetch(base+vec2(1, 2), hi)

	lb, lc := fastLuma(cb), fastLuma(cc)
	le, lf, lg, lh := fastLuma(ce), fastLuma(cf), fastLuma(cg), fastLuma(ch)
	li, lj, lk, ll := fastLuma(ci), fastLuma(cj), fastLuma(ck), fastLuma(cl)
	ln, lo := fastLuma(cn), fastLuma(co)

	wS := (1.0 - fp.x) * (1.0 - fp.y)
	wT := fp.x * (1.0 - fp.y)
	wU := (1.0 - fp.x) * fp.y
	wV := fp.x * fp.y

	dir := vec2(0.0)
	length := 0.0
	dir, length = easuSet(dir, length, wS, lb, le, lf, lg, lj)
	dir, length = easuSet(dir, length, wT, lc, lf, lg, lh, lk)
	dir, length = easuSet(dir, length, wU, lf, li, lj, lk, ln)
	dir, length = easuSet(dir, length, wV, lg, lj, lk, ll, lo)

	dir2 := dot(dir, dir)
	if dir2 < 1.0/32768.0 {
		dir = vec2(1.0, 0.0)
	} else {
		dir *= inversesqrt(dir2)
	}
	length *= 0.5
	length *= length
	stretch := dot(dir, dir) / max(abs(dir.x), abs(dir.y))
	lenXY := vec2(1.0+(stretch-1.0)*length, 1.0-0.5*length)
	lob := 0.5 + ((0.25-0.04)-0.5)*length
	clp := 1.0 / lob

	aC := vec3(0.0)
	aW := 0.0
	w := easuWeight(vec2(0, -1)-fp, dir, lenXY, lob, clp)
	aC += cb * w
	aW += w
	w = easuWeight(vec2(1, -1)-fp, dir, lenXY, lob, clp)
	aC += cc * w
	aW += w
	w = easuWeight(vec2(-1, 0)-fp, dir, lenXY, lob, clp)
	aC += ce * w
	aW += w
	w = easuWeight(vec2(0, 0)-fp, dir, lenXY, lob, clp)
	aC += cf * w
	aW += w
	w = easuWeight(vec2(1, 0)-fp, dir, lenXY, lob, clp)
	aC += cg * w
	aW += w
	w = easuWeight(vec2(2, 0)-fp, dir, lenXY, lob, clp)
	aC += ch * w
	aW += w
	w = easuWeight(vec2(-1, 1)-fp, dir, lenXY, lob, clp)
	aC += ci * w
	aW += w
	w = easuWeight(vec2(0, 1)-fp, dir, lenXY, lob, clp)
	aC += cj * w
	aW += w
	w = easuWeight(vec2(1, 1)-fp, dir, lenXY, lob, clp)
	aC += ck * w
	aW += w
	w = easuWeight(vec2(2, 1)-fp, dir, lenXY, lob, clp)
	aC += cl * w
	aW += w
	w = easuWeight(vec2(0, 2)-fp, dir, lenXY, lob, clp)
	aC += cn * w
	aW += w
	w = easuWeight(vec2(1, 2)-fp, dir, lenXY, lob, clp)
	aC += co * w
	aW += w

	min4 := min(min(cf, cg), min(cj, ck))
	max4 := max(max(cf, cg), max(cj, ck))
	rgb := clamp(aC/max(aW, 1e-5), min4, max4)
	return vec4(clamp(rgb, vec3(0.0), vec3(1.0)), 1.0)
}
`

	// AMD FSR 1.0 RCAS (5-tap robust contrast-adaptive sharpening). Tightens
	// upscaled edges on the display grid while limiting overshoot to avoid
	// bright/dark halos and attenuating compression noise.
	liveRCASShaderSource = `package main

var Sharpness float

func fetch(p vec2, hi vec2) vec3 {
	return image0At(clamp(p, vec2(0), hi) + 0.5).rgb
}

func fastLuma(c vec3) float {
	return 0.5*c.g + 0.25*(c.r+c.b)
}

func Fragment(dst vec4, pos vec2) vec4 {
	size := image0Size()
	hi := size - vec2(1.0)
	base := floor((pos / rectSize()) * size)

	b := fetch(base+vec2(0, -1), hi)
	d := fetch(base+vec2(-1, 0), hi)
	center := image0At(base + 0.5)
	if center.a == 0 {
		return vec4(0.0)
	}
	e := center.rgb
	f := fetch(base+vec2(1, 0), hi)
	h := fetch(base+vec2(0, 1), hi)

	bL, dL, eL, fL, hL := fastLuma(b), fastLuma(d), fastLuma(e), fastLuma(f), fastLuma(h)
	min4 := min(min(bL, dL), min(fL, hL))
	max4 := max(max(bL, dL), max(fL, hL))

	hitMin := min(min4, eL) / max(4.0*max4, 1e-5)
	hitMax := (1.0 - max(max4, eL)) / max(4.0*(1.0-min4), 1e-5)
	const limit = 0.25 - 1.0/16.0
	lobe := max(-limit, min(0.0, -min(hitMin, hitMax))) * Sharpness

	nz := 0.25*(bL+dL+fL+hL) - eL
	rMin := min(min4, eL)
	rMax := max(max4, eL)
	nz = clamp(abs(nz)/max(rMax-rMin, 1e-5), 0.0, 1.0)
	lobe *= -0.5*nz + 1.0

	rgb := (lobe*(b+d+f+h) + e) / (4.0*lobe + 1.0)
	return vec4(clamp(rgb, vec3(0.0), vec3(1.0)), 1.0)
}
`

	// 16-tap cubic downscaler with soft 2x2 anti-ringing clamp for mild
	// viewport downscaling (e.g. 2K source shown in a non-fullscreen 2195x1236
	// stage), keeping thin UI/text strokes sharper than hardware bilinear.
	liveDownscaleShaderSource = `package main

func fetch(p vec2, hi vec2) vec4 {
	return image0At(clamp(p, vec2(0), hi) + 0.5)
}

func downscaleWeights(t float, ratio float) vec4 {
	// Symmetrize the Catmull-Rom correction so it adds no contrast
	// to alternating pixels at any subpixel phase.
	linear := vec4(0.0, 1.0-t, t, 0.0)
	sharp := linear + 0.25*t*(1.0-t)*vec4(-1.0, 1.0, 1.0, -1.0)
	// A linearly interpolated [1 2 1]/4 filter suppresses alternating
	// single-pixel lines as the viewport approaches half resolution.
	low := 0.25*vec4(1.0-t, 2.0-t, 1.0+t, t)
	return mix(low, sharp, clamp((ratio-0.5)/0.30, 0.0, 1.0))
}

func Fragment(dst vec4, pos vec2) vec4 {
	srcSize := image0Size()
	hi := srcSize - vec2(1.0)
	pp := (pos/rectSize())*srcSize - 0.5
	base := floor(pp)
	fp := pp - base

	c00 := fetch(base+vec2(0, 0), hi)
	if c00.a == 0 {
		return vec4(0.0)
	}
	c10 := fetch(base+vec2(1, 0), hi).rgb
	c01 := fetch(base+vec2(0, 1), hi).rgb
	c11 := fetch(base+vec2(1, 1), hi).rgb

	ratio := rectSize()*pixelScale()/srcSize
	wx := downscaleWeights(fp.x, ratio.x)
	wy := downscaleWeights(fp.y, ratio.y)

	row0 := fetch(base+vec2(-1, -1), hi).rgb*wx.x + fetch(base+vec2(0, -1), hi).rgb*wx.y + fetch(base+vec2(1, -1), hi).rgb*wx.z + fetch(base+vec2(2, -1), hi).rgb*wx.w
	row1 := fetch(base+vec2(-1, 0), hi).rgb*wx.x + c00.rgb*wx.y + c10*wx.z + fetch(base+vec2(2, 0), hi).rgb*wx.w
	row2 := fetch(base+vec2(-1, 1), hi).rgb*wx.x + c01*wx.y + c11*wx.z + fetch(base+vec2(2, 1), hi).rgb*wx.w
	row3 := fetch(base+vec2(-1, 2), hi).rgb*wx.x + fetch(base+vec2(0, 2), hi).rgb*wx.y + fetch(base+vec2(1, 2), hi).rgb*wx.z + fetch(base+vec2(2, 2), hi).rgb*wx.w

	rgb := row0*wy.x + row1*wy.y + row2*wy.z + row3*wy.w
	min4 := min(min(c00.rgb, c10), min(c01, c11))
	max4 := max(max(c00.rgb, c10), max(c01, c11))
	rgb = clamp(rgb, min4-vec3(0.03), max4+vec3(0.03))
	return vec4(clamp(rgb, vec3(0.0), vec3(1.0)), 1.0)
}
`
)

const (
	liveUpscaleMinRatio   = 1.05
	liveDownscaleMinRatio = 0.50
	liveDownscaleMaxRatio = 0.98
	liveUpscaleMaxSide    = 4096
)

type liveUpscaleShaders struct {
	easu      *shader.Shader
	rcas      *shader.Shader
	sharpness shader.Uniform
}

var getLiveUpscaleShaders = sync.OnceValue(func() *liveUpscaleShaders {
	easu, err := shader.Compile(liveEASUShaderSource)
	if err != nil {
		return nil
	}
	rcas, err := shader.Compile(liveRCASShaderSource)
	if err != nil {
		return nil
	}
	return &liveUpscaleShaders{
		easu:      easu,
		rcas:      rcas,
		sharpness: rcas.Uniform("Sharpness"),
	}
})

var getLiveDownscaleShader = sync.OnceValue(func() *shader.Shader {
	s, _ := shader.Compile(liveDownscaleShaderSource)
	return s
})

func fitContainRect(box ui.Rect, w, h float32) ui.Rect {
	if w <= 0 || h <= 0 || box.W <= 0 || box.H <= 0 {
		return ui.Rect{}
	}
	scale := min(box.W/w, box.H/h)
	fw, fh := w*scale, h*scale
	return ui.Rect{X: box.X + (box.W-fw)/2, Y: box.Y + (box.H-fh)/2, W: fw, H: fh}
}

func liveRCASSharpness(upscaleRatio float32) float32 {
	if upscaleRatio <= liveUpscaleMinRatio {
		return 0
	}
	t := min(max((upscaleRatio-liveUpscaleMinRatio)/(1.5-liveUpscaleMinRatio), 0), 1)
	return 0.25 + 0.50*t
}

type livePictureRenderer struct {
	srcCanvas, easuCanvas *ui.Canvas
	srcGen                uint64
	rcasValues            *shader.Values
	forceShader           bool
}

func (r *livePictureRenderer) reset() {
	r.srcCanvas, r.easuCanvas = nil, nil
}

func canvasMatches(cv *ui.Canvas, w, h int) bool {
	if cv == nil {
		return false
	}
	cw, ch := cv.Size()
	return cw == w && ch == h
}

func (r *livePictureRenderer) draw(p *ui.Painter, box ui.Rect, pic livePicture, frameGen uint64) {
	if pic.src == nil {
		return
	}
	srcW, srcH := pic.width, pic.height
	fitted := fitContainRect(box, float32(srcW), float32(srcH))
	if fitted.W <= 0 || fitted.H <= 0 {
		return
	}
	scale := p.Scale()
	if scale <= 0 {
		scale = 1
	}
	physW := int(math.Round(float64(fitted.W * scale)))
	physH := int(math.Round(float64(fitted.H * scale)))
	ratio := min(float32(physW)/float32(srcW), float32(physH)/float32(srcH))
	// A GPU backend can skip either pass if its driver rejects the shader.
	// Keep the direct image underneath; a missing pass is transparent.
	p.Image(pic.src, box, ui.Contain)
	upscale := ratio > liveUpscaleMinRatio && max(physW, physH) <= liveUpscaleMaxSide
	mildDownscale := physW < srcW && physH < srcH && ratio >= liveDownscaleMinRatio && ratio < liveDownscaleMaxRatio && max(srcW, srcH) <= liveUpscaleMaxSide
	if (!p.Accelerated() && !r.forceShader) || (!upscale && !mildDownscale) {
		r.reset()
		return
	}

	resized := !canvasMatches(r.srcCanvas, srcW, srcH)
	if resized {
		r.srcCanvas = ui.NewCanvas(srcW, srcH)
	}
	sourceChanged := resized || r.srcGen != frameGen
	if sourceChanged {
		r.srcCanvas.Draw(p, func(cp *ui.Painter) {
			cp.Image(pic.src, ui.Rect{W: float32(srcW), H: float32(srcH)}, ui.FillBox)
		})
		r.srcGen = frameGen
	}

	if mildDownscale {
		r.easuCanvas = nil
		if downscale := getLiveDownscaleShader(); downscale != nil {
			downscale.Draw(p, fitted, shader.Options{
				Images: [4]*ui.Bitmap{r.srcCanvas.Bitmap()},
			})
		}
		return
	}

	shaders := getLiveUpscaleShaders()
	if shaders == nil {
		return
	}
	if r.rcasValues == nil {
		r.rcasValues = shaders.rcas.NewValues()
	}

	resizeEASU := !canvasMatches(r.easuCanvas, physW, physH)
	if resizeEASU {
		r.easuCanvas = ui.NewCanvas(physW, physH)
	}
	if sourceChanged || resizeEASU {
		r.easuCanvas.Draw(p, func(cp *ui.Painter) {
			shaders.easu.Draw(cp, ui.Rect{W: float32(physW), H: float32(physH)}, shader.Options{
				Images: [4]*ui.Bitmap{r.srcCanvas.Bitmap()},
			})
		})
	}

	r.rcasValues.Float(shaders.sharpness, liveRCASSharpness(ratio))
	shaders.rcas.Draw(p, fitted, shader.Options{
		Images: [4]*ui.Bitmap{r.easuCanvas.Bitmap()},
		Values: r.rcasValues,
	})
}
