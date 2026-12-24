package desktop

import (
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/locales"
)

var (
	formatBold      = outlineIcon(`<path stroke-width="2.6" d="M6 4h7a4 4 0 0 1 0 8H6zm0 8h8a4 4 0 0 1 0 8H6z"/>`)
	formatItalic    = outlineIcon(`<path d="M10 4h10M4 20h10M15 4 9 20"/>`)
	formatStrike    = outlineIcon(`<path d="M17 7c-1-5-11-4-10 1 0 2 2 3 5 4s6 2 5 5c-1 4-9 4-11 0M3 12h18"/>`)
	formatUnderline = outlineIcon(`<path d="M6 4v7a6 6 0 0 0 12 0V4M5 21h14"/>`)
	formatLink      = outlineIcon(`<path d="M10 13a5 5 0 0 0 7 0l3-3a5 5 0 0 0-7-7l-2 2M14 11a5 5 0 0 0-7 0l-3 3a5 5 0 0 0 7 7l2-2"/>`)
	formatQuote     = outlineIcon(`<path d="M4 4v16M9 6h11M9 12h8M9 18h11"/>`)
	formatCode      = outlineIcon(`<path d="m7 7-5 5 5 5m10-10 5 5-5 5M14 4l-4 16"/>`)
	formatList      = outlineIcon(`<path d="M9 5h12M9 12h12M9 19h12M3 5h1M3 12h1M3 19h1"/>`)
	formatSpoiler   = outlineIcon(`<path d="m3 3 18 18M9 5a11 11 0 0 1 13 7l-3 4m-3 2a11 11 0 0 1-14-6l4-5m4 3a3 3 0 0 0 4 4"/>`)
	formatHeading   = outlineIcon(`<path stroke-width="2.3" d="M5 4v16M19 4v16M5 12h14"/>`)
	formatMore      = outlineIcon(`<path stroke-width="3.5" d="M5 12h.1M12 12h.1M19 12h.1"/>`)
)

func (w *Window) renderChatEditor(openLink func()) ui.Element {
	doc := w.composer
	height := ui.NewSignal[float32](24)
	ui.AfterFrame(func() {
		if h, ok := doc.ContentHeight(); ok {
			height.Set(min(168, max(24, h)))
		}
	})
	paste := func() bool { return w.pasteImage(ui.Current().Clipboard().Text()) }
	ed := richtext.EditorBase(doc, richtext.EditorOptions{
		Label: locales.SendMessage(), FontSize: 13.5, LineHeight: 1.4,
		OnLink: openChatLink, OnLinkCommand: openLink,
		TagStyle: chatMarkStyle,
		OnChange: func() {
			// MyGo ends tags at their edges. Keep a toggled mark across
			// keystrokes until the user moves the caret or turns it off.
			a, b := doc.Selection()
			if a == b && b > 0 {
				prev := doc.Text().AttributesAt(b - 1)
				if prev.Tag != "" || prev.Code {
					doc.SetTypingAttributes(prev)
				}
			}
		},
		OnCommand: func(cmd string) bool { return cmd == "paste" && paste() },
		OnKey: func(key ui.Key, mods ui.Modifiers) bool {
			switch {
			case key == ui.KeyEnter && mods == 0:
				w.sendCurrentMessage()
				return true
			case key == ui.KeyV && mods == ui.Cmd:
				return paste()
			}
			return false
		},
	}).Disabled(func() bool { return w.snapshot.Get().Status != ts.StatusConnected }).FocusRing(false).
		Style(s.Grow(1), s.MinWidth(0), s.Height(height))
	ui.Show(func() bool { return doc.Text().Len() == 0 && !ed.Focused() }, func() {
		ui.Text(func() string {
			if w.snapshot.Get().Status != ts.StatusConnected {
				return locales.ConnectToSend()
			}
			if w.draftImage.Get() != nil {
				return locales.AddComment()
			}
			return locales.SendMessage()
		}).IgnoreInput(true).AccessHidden(true).Style(s.Position(s.Absolute), s.Left(16), s.Top(12), s.FontSize(13.5), s.TextColor(s.Palette.TextMuted))
	})
	return ed
}

func (w *Window) renderFormatToolbar(focus func()) func() {
	doc := w.composer
	linkOpen := ui.NewSignal(false)
	preview := ui.NewSignal(false)
	openLink := func() { linkOpen.Set(true) }
	format := ui.NewMemoFunc(doc.Formatting, func(a, b richtext.Formatting) bool { return a == b })
	run := func(fn func()) func() { return func() { fn(); focus() } }
	var link ui.Element
	ui.Toolbar(func() {
		button := func(icon *ui.SVG, label string, active func(richtext.Formatting) bool) ui.Element {
			b := ui.ButtonBase().Label(label).Tooltip(label).Style(s.Width(29), s.Height(28), s.Radius(6), s.Align(s.Center), s.Justify(s.Center), s.Hover(s.Background(s.Palette.SurfaceHover)))
			on := func() bool { return active != nil && active(format.Get()) }
			if active != nil {
				b.Style(s.When(on, s.Background(s.Palette.Accent.Alpha(0.15))))
			}
			b.Children(func() {
				ic := ui.Icon(icon).Style(s.FontSize(16), s.TextColor(s.Palette.TextMuted))
				if active != nil {
					ic.Style(s.When(on, s.TextColor(s.Palette.Accent)))
				}
			})
			return b
		}
		button(formatBold, locales.FormatBold(), func(f richtext.Formatting) bool { return f.Bold == richtext.FormatOn }).OnClick(run(doc.ToggleBold))
		button(formatItalic, locales.FormatItalic(), func(f richtext.Formatting) bool { return f.Italic == richtext.FormatOn }).OnClick(run(doc.ToggleItalic))
		button(formatStrike, locales.FormatStrike(), func(f richtext.Formatting) bool { return f.Strikethrough == richtext.FormatOn }).OnClick(run(doc.ToggleStrikethrough))
		button(formatUnderline, locales.FormatUnderline(), func(f richtext.Formatting) bool { return f.Underline == richtext.FormatOn }).OnClick(run(doc.ToggleUnderline))
		link = button(formatLink, locales.FormatLink(), func(f richtext.Formatting) bool { return f.Link != "" }).OnClick(openLink)
		button(formatQuote, locales.FormatQuote(), func(f richtext.Formatting) bool { return f.Paragraph.Quote }).OnClick(run(doc.ToggleQuote))
		button(formatCode, locales.FormatBlock(), func(f richtext.Formatting) bool { return f.Paragraph.CodeBlock }).OnClick(run(doc.ToggleCodeBlock))
		button(formatList, locales.FormatList(), func(f richtext.Formatting) bool { return f.Paragraph.List != richtext.NoList }).Menu(func(m *ui.Menu) {
			for _, item := range []struct {
				label string
				kind  richtext.ListKind
			}{
				{locales.FormatBullets(), richtext.Bullets},
				{locales.FormatNumber(), richtext.Numbers},
				{locales.FormatTasks(), richtext.Tasks},
			} {
				m.Item(item.label).Checked(format.Peek().Paragraph.List == item.kind).OnClick(run(func() { doc.ToggleList(item.kind) }))
			}
		})
		button(formatSpoiler, locales.FormatSpoiler(), func(f richtext.Formatting) bool { return f.Attributes.Tag == "||" }).Menu(func(m *ui.Menu) {
			m.Item(locales.FormatSpoiler()).OnClick(run(func() { toggleChatMark(doc, "||") }))
			m.Item(locales.FormatDetails()).OnClick(run(func() { wrapChatSelection(doc, ":::details "+locales.FormatDetails()+"\n", "\n:::") }))
		})
		button(formatHeading, locales.FormatHeading(), func(f richtext.Formatting) bool { return f.Paragraph.Heading != 0 }).Menu(func(m *ui.Menu) {
			for i := range 7 {
				label := locales.FormatBody()
				if i > 0 {
					label = locales.FormatTitle(strconv.Itoa(i))
				}
				m.Item(label).Radio(format.Peek().Paragraph.Heading == i).OnClick(run(func() { doc.SetHeading(i) }))
			}
		})
		button(formatMore, locales.FormatMore(), nil).Menu(func(m *ui.Menu) {
			m.Item(locales.FormatCode()).Checked(format.Peek().Code == richtext.FormatOn).OnClick(run(doc.ToggleCode))
			for _, item := range []struct{ label, mark string }{{locales.FormatHighlight(), "=="}, {locales.FormatSup(), "^"}, {locales.FormatSub(), "~"}, {locales.FormatMath(), "$"}} {
				m.Item(item.label).Checked(format.Peek().Attributes.Tag == item.mark).OnClick(run(func() { toggleChatMark(doc, item.mark) }))
			}
			m.Submenu(locales.FormatAlign(), func(m *ui.Menu) {
				for i, label := range []string{locales.FormatLeft(), locales.FormatCenter(), locales.FormatRight()} {
					m.Item(label).Radio(format.Peek().Paragraph.Align == richtext.Alignment(i)).OnClick(run(func() { doc.SetAlign(richtext.Alignment(i)) }))
				}
				m.Item(locales.FormatJustify()).OnClick(run(func() { wrapChatSelection(doc, ":::justify\n", "\n:::") }))
			})
			m.Separator()
			m.Item(locales.FormatTable()).OnClick(run(func() {
				col := locales.FormatColumn()
				doc.Insert(richtext.ParseMarkdown("| " + col + " 1 | " + col + " 2 |\n|---|---|\n|   |   |"))
			}))
			m.Item(locales.FormatDiagram()).OnClick(run(func() {
				doc.FormatParagraphs(func(p *richtext.ParagraphStyle) { p.CodeBlock = true; p.CodeInfo = "mermaid" })
			}))
			m.Item(locales.FormatMathBlock()).OnClick(run(func() { wrapChatSelection(doc, "$$\n", "\n$$") }))
			m.Submenu(locales.FormatNote(), func(m *ui.Menu) {
				for _, kind := range []string{"NOTE", "TIP", "IMPORTANT", "WARNING", "CAUTION"} {
					m.Item(kind).OnClick(run(func() { wrapChatSelection(doc, "> [!"+kind+"]\n> ", "") }))
				}
			})
			m.Item(locales.FormatFootnote()).OnClick(run(func() { insertChatFootnote(doc) }))
			m.Item(locales.FormatRule()).OnClick(run(func() { doc.Insert(richtext.NewText("\n\n---\n")) }))
			m.Separator()
			m.Item(locales.FormatClear()).OnClick(run(func() {
				doc.Format(func(a *richtext.Attributes) { *a = richtext.Attributes{} })
				doc.FormatParagraphs(func(p *richtext.ParagraphStyle) { *p = richtext.ParagraphStyle{} })
			}))
			m.Item(locales.FormatPreview()).Checked(preview.Peek()).OnClick(run(func() { preview.Set(!preview.Peek()) }))
			m.Item(locales.FormatSource()).OnClick(func() { ui.Current().Clipboard().SetText(chatMarkdown(doc.Text())) })
		})
	}).Label(locales.FormatToolbar()).Disabled(func() bool { return w.snapshot.Get().Status != ts.StatusConnected }).Style(s.Width(s.Fill), s.Gap(2), s.Padding(6, 9, 0, 9))
	ui.Popover(link, linkOpen, func(panel ui.Element) {
		prev := format.Peek().Link
		value := ui.NewSignal(prev)
		apply := func() {
			u := chatURL(value.Peek())
			if u == "" {
				return
			}
			doc.SetLink(u)
			linkOpen.Set(false)
			focus()
		}
		panel.MaterialFunc(w.panelGlass).Style(panelMotion, popoverSurface, s.Padding(12), s.Gap(8)).Children(func() {
			ui.TextInput(value).Placeholder("https://").OnSubmit(apply).Label(locales.FormatURL()).AutoFocus().Style(s.Width(260))
			ui.Show(func() bool { return value.Get() != "" && chatURL(value.Get()) == "" }, func() { ui.Text(locales.FormatInvalidLink()).Style(s.TextColor(s.Palette.Danger), s.FontSize(12)) })
			ui.Row().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				if prev != "" {
					ui.Button(locales.FormatRemoveLink()).OnClick(func() { doc.SetLink(""); linkOpen.Set(false); focus() })
				}
				ui.Spacer()
				ui.PrimaryButton(locales.Done()).Disabled(func() bool { return chatURL(value.Get()) == "" }).OnClick(apply)
			})
		})
	})
	ui.Show(func() bool { return preview.Get() && doc.Text().Len() != 0 }, func() {
		ui.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(140)).Children(func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(10, 16), s.Gap(4), s.Background(s.Palette.Surface)).Children(func() {
				ui.DynamicOn(func() string { return chatMarkdown(doc.Text()) }, renderChatText)
			})
		})
	})
	return openLink
}

func toggleChatMark(doc *richtext.Document, mark string) {
	enable := doc.Formatting().Attributes.Tag != mark
	doc.Format(func(a *richtext.Attributes) {
		a.Tag = ""
		if enable {
			a.Tag = mark
		}
	})
}

func chatMarkStyle(mark string) s.Attr {
	switch mark {
	case "==":
		return s.Background(s.RGBA(240, 183, 36, 0.32))
	case "||":
		return s.Background(s.RGBA(120, 130, 145, 0.35))
	case "^", "~":
		return s.Of(s.FontSize(10), s.TextColor(s.Palette.Accent))
	case "$":
		return s.Background(s.RGBA(51, 136, 187, 0.18))
	}
	return s.Of()
}

func insertChatFootnote(doc *richtext.Document) {
	text := doc.Text().String()
	ref := "[^1]"
	for i := 2; strings.Contains(text, ref); i++ {
		ref = "[^" + strconv.Itoa(i) + "]"
	}
	anchor, caret := doc.Selection()
	at := max(anchor, caret)
	doc.Edit(func(e *richtext.Edit) {
		e.ReplaceString(at, at, ref, richtext.Attributes{})
		end := e.Text().Len()
		e.ReplaceString(end, end, "\n\n"+ref+": ", richtext.Attributes{})
		end = e.Text().Len()
		e.Select(end, end)
	})
}

func wrapChatSelection(doc *richtext.Document, before, after string) {
	a, b := doc.Selection()
	a, b = min(a, b), max(a, b)
	start, _ := doc.Text().ParagraphRange(a)
	_, end := doc.Text().ParagraphRange(b)
	if a > start {
		before = "\n" + before
	}
	if b < end {
		after += "\n"
	}
	doc.Edit(func(e *richtext.Edit) {
		if strings.HasSuffix(before, "\n> ") {
			for pos := b; pos > a; {
				line, _ := e.Text().ParagraphRange(pos)
				if line <= a {
					break
				}
				e.ReplaceString(line, line, "> ", richtext.Attributes{})
				b += 2
				pos = line - 1
			}
		}
		if after != "" {
			e.ReplaceString(b, b, after, richtext.Attributes{})
		}
		e.ReplaceString(a, a, before, richtext.Attributes{})
		n := len([]rune(before))
		e.Select(a+n, b+n)
	})
}
