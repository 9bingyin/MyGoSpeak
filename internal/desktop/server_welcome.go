package desktop

import (
	"regexp"
	"strconv"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"
	"golang.org/x/image/colornames"
)

var welcomeTag = regexp.MustCompile(`(?i)\[(?:color[= ][^\]\n]+|size[= ][^\]\n]+|/color|/size)\]`)

// TeamSpeak's relative sizes follow CSS xx-small through xxx-large.
var welcomeSizes = map[string]float32{"-3": 9, "-2": 10, "-1": 12, "+1": 17, "+2": 21, "+3": 28, "+4": 42}

func renderServerWelcome(message string, openLink func(string)) {
	if oversizedChatText(message) {
		renderChatText(message)
		return
	}
	protected, restore := protectChatLiterals(message)
	renderMessageMarkdown(protected, restore, openLink)
}

// MyGo may rebuild individual blocks. Index their starting styles once, in
// document order, and only interpret tags in text, never in code or URLs.
func (style welcomeStyle) blockStyles(doc *parser.Document) map[int]welcomeStyle {
	starts := make(map[int]welcomeStyle)
	for j := 1; j < doc.Len(); j++ {
		kind := doc.Block(j).Kind
		if kind != parser.Paragraph && kind != parser.Heading {
			continue
		}
		before := style
		styled := before.color.IsSet() || before.size != 0
		for _, in := range doc.Inlines(j) {
			if in.Kind == parser.Text && style.scan(in.Text, nil) {
				styled = true
			}
		}
		if styled {
			starts[j] = before
		}
	}
	return starts
}

func styledBlocks(initial welcomeStyle, align s.Alignment, onLink func(string) bool) func(*parser.Document, int) bool {
	var theme *markdown.Theme
	var starts map[int]welcomeStyle
	return func(doc *parser.Document, i int) bool {
		if starts == nil {
			starts = initial.blockStyles(doc)
			theme = markdown.DefaultTheme(ui.Current().Theme())
		}
		style, ok := starts[i]
		if !ok {
			return false
		}
		size := float32(13)
		weight := s.Regular
		if b := doc.Block(i); b.Kind == parser.Heading {
			heading := theme.Headings[b.Level-1]
			size *= heading.Size
			weight = heading.Weight
		}
		in := doc.Inlines(i)
		ui.RichText(func() {
			style.render(in, theme, size, onLink)
		}).Selectable().Style(s.Width(s.Fill), s.TextAlign(align), s.LineHeight(1.45), s.FontSize(size), s.FontWeight(weight))
		return true
	}
}

// Each opening tag saves the previous value without copying the whole stack.
type welcomeStyle struct {
	color               s.Color
	size                float32
	prevColor, prevSize *welcomeStyle
}

func (w *welcomeStyle) scan(text string, write func(string)) bool {
	tags := welcomeTag.FindAllStringIndex(text, -1)
	start := 0
	for _, m := range tags {
		if write != nil && start < m[0] {
			write(text[start:m[0]])
		}
		w.apply(strings.ToLower(text[m[0]+1 : m[1]-1]))
		start = m[1]
	}
	if write != nil && start < len(text) {
		write(text[start:])
	}
	return len(tags) != 0
}

func parseWelcomeSize(raw string) (float32, bool) {
	if size, ok := welcomeSizes[raw]; ok {
		return size, true
	}
	if n, err := strconv.ParseFloat(raw, 32); err == nil && n > 0 {
		return max(9, min(float32(n), 42)), true
	}
	return 0, false
}

func (w *welcomeStyle) apply(tag string) {
	switch {
	case tag == "/color" && w.prevColor != nil:
		w.color, w.prevColor = w.prevColor.color, w.prevColor.prevColor
	case tag == "/size" && w.prevSize != nil:
		w.size, w.prevSize = w.prevSize.size, w.prevSize.prevSize
	case strings.HasPrefix(tag, "size"):
		prev := *w
		w.prevSize = &prev
		if size, ok := parseWelcomeSize(strings.TrimSpace(tag[5:])); ok {
			w.size = size
		}
	case strings.HasPrefix(tag, "color"):
		prev := *w
		w.prevColor = &prev
		value := strings.TrimSpace(tag[6:])
		if named, ok := colornames.Map[value]; ok {
			w.color = s.RGB(named.R, named.G, named.B)
		} else if c, err := s.ParseHex(value); err == nil {
			w.color = c
		}
	}
}

func (w *welcomeStyle) render(in []parser.Inline, theme *markdown.Theme, base float32, onLink func(string) bool) {
	var underline, mark bool
	var script string
	var walk func(int, int, s.Attr, string)
	walk = func(start, end int, attrs s.Attr, link string) {
		write := func(text string) ui.Element {
			var span ui.Element
			if link != "" {
				span = ui.Link(text, "").OnClick(func() { onLink(link) })
			} else {
				span = ui.Text(text)
			}
			span.Style(attrs)
			if w.color.IsSet() {
				span.Style(s.TextColor(w.color))
			}
			if underline {
				span.Style(s.Underline(true))
			}
			if mark {
				span.Style(s.Background(theme.Mark))
			}
			size := w.size
			if size == 0 {
				size = base
			}
			if script != "" {
				shift := -0.2 * size
				if script == "<sup>" {
					shift = 0.35 * size
				}
				span.Style(s.BaselineShift(shift))
				size *= 0.75
			}
			return span.Style(s.FontSize(size))
		}
		for k := start; k < end; k = in[k].Next {
			n := in[k]
			switch n.Kind {
			case parser.Text:
				w.scan(n.Text, func(text string) { write(text) })
			case parser.SoftBreak, parser.LineBreak:
				write("\n")
			case parser.Strong:
				walk(k+1, n.Next, s.Of(attrs, s.FontWeight(theme.StrongWeight)), link)
			case parser.Emphasis:
				walk(k+1, n.Next, s.Of(attrs, s.Italic(true)), link)
			case parser.Strikethrough:
				walk(k+1, n.Next, s.Of(attrs, s.Strikethrough(true)), link)
			case parser.Link:
				dest := n.Dest
				if !strings.HasPrefix(dest, "reveal:") && chatURL(dest) == "" {
					dest = ""
				}
				walk(k+1, n.Next, attrs, dest)
			case parser.Image:
				write("[" + parser.PlainText(in[k+1:n.Next]) + "]")
			case parser.Code, parser.Math:
				write(n.Text).Style(s.Font(theme.CodeFont), s.Background(theme.CodeBackground))
			case parser.HTML:
				switch n.Text {
				case "<u>", "</u>":
					underline = n.Text == "<u>"
				case "<mark>", "</mark>":
					mark = n.Text == "<mark>"
				case "<sup>", "<sub>":
					script = n.Text
				case "</sup>", "</sub>":
					script = ""
				default:
					write(n.Text)
				}
			default:
				write(n.Text)
			}
		}
	}
	walk(0, len(in), s.Of(), "")
}
