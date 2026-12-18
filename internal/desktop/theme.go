package desktop

import (
	"cmp"
	"runtime"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"mygospeak/internal/storage"
	"mygospeak/locales"
)

type themePreset struct {
	key    string
	name   string
	base   *ui.Theme
	colors map[string]s.Color
}

var accentNames = [...]string{"Mauve", "Pink", "Flamingo", "Rosewater", "Red", "Maroon", "Peach", "Yellow", "Green", "Teal", "Sky", "Sapphire", "Blue", "Lavender"}

// Catppuccin palette: https://github.com/catppuccin/palette
var lightThemes = []themePreset{
	defaultTheme(ui.LightTheme()),
	catppuccin("latte", "Latte", ui.LightTheme(), "#eff1f5", "#e6e9ef", "#ccd0da", "#bcc0cc", "#4c4f69", "#6c6f85",
		[14]string{"#8839ef", "#ea76cb", "#dd7878", "#dc8a78", "#d20f39", "#e64553", "#fe640b",
			"#df8e1d", "#40a02b", "#179299", "#04a5e5", "#209fb5", "#1e66f5", "#7287fd"}),
}

var darkThemes = []themePreset{
	defaultTheme(ui.DarkTheme()),
	catppuccin("frappe", "Frappé", ui.DarkTheme(), "#303446", "#292c3c", "#414559", "#51576d", "#c6d0f5", "#a5adce",
		[14]string{"#ca9ee6", "#f4b8e4", "#eebebe", "#f2d5cf", "#e78284", "#ea999c", "#ef9f76",
			"#e5c890", "#a6d189", "#81c8be", "#99d1db", "#85c1dc", "#8caaee", "#babbf1"}),
	catppuccin("macchiato", "Macchiato", ui.DarkTheme(), "#24273a", "#1e2030", "#363a4f", "#494d64", "#cad3f5", "#a5adcb",
		[14]string{"#c6a0f6", "#f5bde6", "#f0c6c6", "#f4dbd6", "#ed8796", "#ee99a0", "#f5a97f",
			"#eed49f", "#a6da95", "#8bd5ca", "#91d7e3", "#7dc4e4", "#8aadf4", "#b7bdf8"}),
	catppuccin("mocha", "Mocha", ui.DarkTheme(), "#1e1e2e", "#181825", "#313244", "#45475a", "#cdd6f4", "#a6adc8",
		[14]string{"#cba6f7", "#f5c2e7", "#f2cdcd", "#f5e0dc", "#f38ba8", "#eba0ac", "#fab387",
			"#f9e2af", "#a6e3a1", "#94e2d5", "#89dceb", "#74c7ec", "#89b4fa", "#b4befe"}),
}

func defaultTheme(t *ui.Theme) themePreset {
	if t.Dark {
		t.Background, t.Surface = s.Hex("#111622"), s.Hex("#141923")
		t.SurfaceHover, t.SurfacePressed = s.Hex("#212b40"), s.Hex("#2c354a")
		t.Border, t.Danger = s.Hex("#2c3140"), s.Hex("#f23f42")
	} else {
		t.Surface, t.SurfaceHover = s.Hex("#f2f4f8"), s.Hex("#edf1f8")
		t.Border = s.Hex("#d8dde7")
	}
	t.Success = s.Hex("#23a55a")
	return themePreset{base: t}
}

func catppuccin(key, name string, t *ui.Theme, base, mantle, surface0, surface1, text, muted string, accents [len(accentNames)]string) themePreset {
	colors := make(map[string]s.Color, len(accents))
	for i, hex := range accents {
		colors[accentNames[i]] = s.Hex(hex)
	}
	t.Background, t.Surface = s.Hex(base), s.Hex(mantle)
	t.SurfaceHover, t.SurfacePressed = s.Hex(surface0), s.Hex(surface1)
	t.Border, t.BorderStrong = t.SurfaceHover, t.SurfacePressed
	t.Text, t.TextMuted = s.Hex(text), s.Hex(muted)
	t.Danger, t.Warning, t.Success = colors["Red"], colors["Yellow"], colors["Green"]
	t.InactiveAccent = t.TextMuted
	return themePreset{key: key, name: name, base: t, colors: colors}
}

func themeIndex(themes []themePreset, key string) int {
	for i, theme := range themes {
		if strings.EqualFold(theme.key, key) || (theme.name != "" && strings.EqualFold(theme.name, key)) {
			return i
		}
	}
	return 0
}

func accentIndex(name string) int {
	for i, accent := range accentNames {
		if strings.EqualFold(accent, name) {
			return i
		}
	}
	return 0
}

func themeModeFromConfig(mode string) int {
	switch mode {
	case storage.ThemeModeDark:
		return 1
	case storage.ThemeModeLight:
		return 2
	default:
		return 0
	}
}

func themeModeToConfig(mode int) string {
	switch mode {
	case 1:
		return storage.ThemeModeDark
	case 2:
		return storage.ThemeModeLight
	default:
		return storage.ThemeModeSystem
	}
}

func (p themePreset) theme(accent int) *ui.Theme {
	prefs := ui.Current().Preferences()
	if p.colors != nil {
		prefs.Accent = p.colors[accentNames[accent]]
	}
	return p.base.WithPreferences(prefs)
}

func (w *Window) applyTheme() {
	c := ui.Current()
	accent := w.themeAccent.Get()
	light, dark := lightThemes[w.lightTheme.Get()], darkThemes[w.darkTheme.Get()]
	switch w.themeMode.Get() {
	case 1:
		c.SetTheme(dark.theme(accent))
	case 2:
		c.SetTheme(light.theme(accent))
	default:
		c.SetThemes(light.theme(accent), dark.theme(accent))
	}
}

func (w *Window) setupGlass() {
	c := ui.Current()
	w.glassEnabled = func() bool { return w.liquidGlass.Get() && !c.Preferences().ReduceTransparency }
	vibrant := c.Vibrancy()
	if win := mygo.CurrentWindow(); win != nil && runtime.GOOS != "linux" {
		ui.Watch(w.glassEnabled, func(on, _ bool) {
			if on {
				win.SetVibrancy(mygo.VibrancyGlass)
			} else {
				win.SetVibrancy(mygo.VibrancyNone)
			}
		})
	}

	// The compositor draws behind the root, outside the glass shader's input.
	c.Root().Style(s.Dynamic(func() s.Attr {
		if !w.glassEnabled() {
			return s.Attr{}
		}
		native := vibrant.Get()
		if c.Preferences().HighContrast || (!native && runtime.GOOS != "linux") {
			return s.Background(colorSidebarBg)
		}
		// Keep text legible over an unblurred desktop or an opposite system theme.
		if !native || w.themeMode.Get() != 0 {
			return s.Background(colorSidebarBg.Alpha(0.82))
		}
		return s.Background(colorSidebarBg.Alpha(0.28))
	}))
}

func (w *Window) glassMaterial(g glass.Glass) ui.Material {
	if !w.glassEnabled() {
		return nil
	}
	return g
}

func (w *Window) panelGlass() ui.Material {
	return w.glassMaterial(glass.Glass{Tint: s.Palette.Surface.Alpha(0.72)})
}

func (w *Window) sidebarGlass() ui.Material {
	tint := s.LightDark(s.Palette.Surface.Alpha(0.78), s.Palette.Surface.Alpha(0.42))
	return w.glassMaterial(glass.Glass{Clarity: 0.35, Tint: tint})
}

func (w *Window) barGlass() ui.Material {
	return w.glassMaterial(glass.Glass{Tint: s.Palette.Accent.Alpha(0.09)})
}

func (w *Window) buttonGlass() ui.Material {
	return w.glassMaterial(glass.Glass{Interactive: true, Tint: s.Palette.Surface.Alpha(0.72)})
}

func (w *Window) renderSettingsAppearanceTab() {
	tags := append([]string{""}, locales.Catalog.Languages()...)
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		ui.Text(locales.Language()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(14), s.FontWeight(s.Medium))
		ui.SelectNamed(w.language, tags, func(tag string) string {
			if tag == "" {
				return locales.System()
			}
			return cmp.Or(i18n.Autonym(tag), tag)
		}).Label(locales.Language()).Style(s.Width(184)).OnChange(func() {
			if w.setLocale != nil {
				// SetLocale can remount the view. Let the config watcher save this edit first.
				w.dispatch(func() { w.setLocale(w.language.Peek()) })
			}
		})
	})
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(16)).Children(func() {
		ui.Text(locales.Mode()).Style(s.Grow(1), s.MinWidth(0), s.FontSize(14), s.FontWeight(s.Medium))
		ui.Segmented(w.themeMode, locales.System(), locales.Dark(), locales.Light())
	})
	renderSettingsSwitchRow(locales.LiquidGlass(), "", w.liquidGlass, locales.EnableLiquidGlass(), nil)
	w.renderThemeChoices(locales.LightTheme(), w.lightTheme, lightThemes)
	w.renderThemeChoices(locales.DarkTheme(), w.darkTheme, darkThemes)
	ui.Show(func() bool { return w.lightTheme.Get() != 0 || w.darkTheme.Get() != 0 }, func() {
		settingsCard(locales.AccentColor(), func() {
			palette := ui.NewMemo(func() *themePreset {
				light, dark := &lightThemes[w.lightTheme.Get()], &darkThemes[w.darkTheme.Get()]
				if dark.colors != nil && (ui.Current().Theme().Dark || light.colors == nil) {
					return dark
				}
				return light
			})
			accents := ui.SegmentedBase(w.themeAccent)
			accents.Group.Label(locales.Accent()).Style(s.Width(s.Fill), s.Direction(s.Horizontal), s.Wrap(true), s.Gap(9)).Children(func() {
				for _, name := range accentNames {
					accents.Segment().Label(name).Tooltip(name).Style(
						s.Width(32), s.Height(32), s.Radius(16), s.Padding(3), s.BorderWidth(2), s.BorderColor(s.Transparent), controlMotion,
						s.Hover(s.Background(colorRowSelectFill)), s.Pressed(s.Scale(0.93)),
						s.Checked(s.BorderColor(s.Palette.Text)),
					).Children(func() {
						ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill), s.Radius(12), s.Background(func() s.Color {
							return palette.Get().colors[name]
						}))
					})
				}
			})
		})
	})
}

func (w *Window) renderThemeChoices(title string, selected *ui.Signal[int], themes []themePreset) {
	ui.Column().Style(s.Width(s.Fill), s.Padding(16), s.Gap(12), s.Radius(12), s.Background(colorElevatedBg)).Children(func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(9)).Children(func() {
			ui.Text(title).Style(s.FontSize(14), s.FontWeight(s.Semibold))
			ui.Show(func() bool { return ui.Current().Theme().Dark == themes[0].base.Dark }, func() {
				ui.Text(locales.InUse()).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		cards := ui.SegmentedBase(selected)
		cards.Group.Label(title).Style(s.Width(s.Fill), s.Direction(s.Horizontal), s.Wrap(true), s.Gap(12)).Children(func() {
			for i, preset := range themes {
				name := cmp.Or(preset.name, locales.Default())
				cards.Segment().Label(title+" "+name).Style(
					s.Direction(s.Vertical), s.Align(s.Center), s.Gap(6), s.Radius(10), controlMotion,
					s.TextColor(s.Palette.TextMuted), s.Hover(s.Y(-1), s.TextColor(s.Palette.Text)), s.Pressed(s.Scale(0.98)),
					s.Checked(s.TextColor(s.Palette.Accent)),
				).Children(func() {
					ui.Box().Style(s.Padding(2), s.Radius(10), s.Background(colorHairline),
						s.When(func() bool { return selected.Get() == i }, s.Background(s.Palette.Accent)),
					).Children(func() {
						renderThemePreview(preset, w.themeAccent)
					})
					ui.Text(name).Style(s.FontSize(13))
				})
			}
		})
	})
}

func renderThemePreview(preset themePreset, accent *ui.Signal[int]) {
	ui.Themed(func() *ui.Theme { return preset.theme(accent.Get()) }).Style(
		s.Width(138), s.Height(72), s.Padding(10, 12), s.Justify(s.SpaceBetween), s.Radius(8),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Text("Aa").Style(s.Grow(1), s.FontSize(19), s.TextColor(s.Palette.Text))
			ui.Text("Ab").Style(s.Padding(3, 6), s.Radius(4), s.FontSize(11), s.Background(s.Palette.Accent.Alpha(0.16)), s.TextColor(s.Palette.Accent))
			ui.Box().Style(s.Width(8), s.Height(18), s.Radius(3), s.Background(s.Palette.Accent))
		})
		ui.Row().Style(s.Gap(4)).Children(func() {
			dots := []s.Color{s.Palette.Danger, s.Palette.Warning, s.Palette.Success, s.Palette.Accent, s.Palette.Text, s.Palette.TextMuted}
			if c := preset.colors; c != nil {
				dots = []s.Color{c["Red"], c["Peach"], c["Yellow"], c["Green"], c["Teal"], c["Blue"], c["Mauve"], c["Pink"]}
			}
			for _, color := range dots {
				ui.Box().Style(s.Width(10), s.Height(10), s.Radius(5), s.Background(color))
			}
		})
	})
}
