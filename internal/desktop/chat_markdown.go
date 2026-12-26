package desktop

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/markdown/parser"
	"github.com/egoist/mygo/ui/richtext"

	"mygospeak/locales"
)

// TS separates paragraphs with one newline. Keep lists, tables and code
// together so MyGo can number, align and fence them as a single block.
func chatMarkdown(t richtext.Text) string {
	marks := chatLiterals{prefix: literalPrefix(t.String())}
	var lines []string
	var group []richtext.Paragraph
	flush := func() {
		if len(group) == 0 {
			return
		}
		p := group[0]
		var text string
		if len(group) == 1 && p.Style == (richtext.ParagraphStyle{}) && len(p.Runs) == 1 && p.Runs[0].Attributes == (richtext.Attributes{}) {
			text = p.Runs[0].Text
		} else {
			text = richtext.TextOf(group...).Markdown()
		}
		if p.Style.Align == richtext.AlignCenter {
			text = ":::center\n" + text + "\n:::"
		}
		if p.Style.Align == richtext.AlignEnd {
			text = ":::right\n" + text + "\n:::"
		}
		lines = append(lines, text)
		group = group[:0]
	}
	for _, p := range t.Paragraphs() {
		if len(group) != 0 {
			prev, cur := group[len(group)-1].Style, p.Style
			sameCode := prev.CodeBlock && cur.CodeBlock && prev.CodeInfo == cur.CodeInfo
			sameTable := prev.Row != richtext.NoRow && cur.Row == richtext.BodyRow
			sameList := prev.List != richtext.NoList && cur.List != richtext.NoList
			if prev.Align != cur.Align || !sameCode && !sameTable && !sameList {
				flush()
			}
		}
		if !p.Style.CodeBlock {
			chatMarks(p.Runs, &marks)
		}
		group = append(group, p)
	}
	flush()
	body := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(marks.pairs) == 0 {
		return body
	}
	return marks.replacer().Replace(body)
}

func chatMarks(runs []richtext.Run, marks *chatLiterals) {
	for i := range runs {
		r := &runs[i]
		a := &r.Attributes
		if a.Link != "" {
			a.Link = chatURL(a.Link)
		}
		if a.Attachment != nil {
			r.Text = a.Attachment.Name
			a.Attachment = nil
		}
		if a.Code {
			continue
		}
		switch a.Tag {
		case "||", "==", "~", "^", "$":
			// Let MyGo escape the text, but not our TS delimiters or TeX.
			mark := marks.hold(a.Tag)
			if a.Tag == "$" {
				r.Text = marks.hold(r.Text)
			}
			if i == 0 || runs[i-1].Attributes.Tag != a.Tag || runs[i-1].Attributes.Code {
				r.Text = mark + r.Text
			}
			if i+1 == len(runs) || runs[i+1].Attributes.Tag != a.Tag || runs[i+1].Attributes.Code {
				r.Text += mark
			}
		}
		if a.Underline {
			a.Underline = false
			mark := marks.hold("++")
			r.Text = mark + r.Text + mark
		}
	}
}

const chatExtensions = parser.Default | parser.ExtDollarMath

var (
	chatFence   = regexp.MustCompile(`(?m)^:::(details|center|right|left|justify)(?:[ \t]+([^\n]*))?\n((?s:.*?))\n:::[ \t]*$`)
	chatSpoiler = regexp.MustCompile(`\|\|([^\n]+?)\|\|`)
	chatBBCode  = regexp.MustCompile(`(?is)\[code\](.*?)\[/code\]`)
	chatBBLink  = regexp.MustCompile(`(?i)\[url(?:=([^\]\s]+))?\]([^\n]+?)\[/url\]`)
	chatBBTag   = regexp.MustCompile(`(?i)\[(/?)(b|i|s|u|strike|spoiler|quote|list|\*|center|left|right|hr)(?:=[^\]\n]*)?\]`)
	chatInline  = regexp.MustCompile(`\\.|\+\+([^\n]+?)\+\+|==([^\n]+?)==|\^([^\s^]+)\^|~~|~([^~\s]+)~`)
)

type chatLiterals struct {
	prefix string
	pairs  []string
}

func literalPrefix(text string) string {
	prefix := "\x00"
	for i := 0; strings.Contains(text, prefix); i++ {
		prefix = "\x00" + strconv.Itoa(i) + ":"
	}
	return prefix
}

func (l *chatLiterals) hold(raw string) string {
	key := l.prefix + strconv.Itoa(len(l.pairs)) + ";"
	l.pairs = append(l.pairs, key, raw)
	return key
}

func (l *chatLiterals) replacer() *strings.Replacer {
	return strings.NewReplacer(l.pairs...)
}

// Temporarily set aside literal spans before translating the TS dialect.
// Neither code samples nor URLs should acquire formatting or trigger actions.
func protectChatLiterals(text string) (string, func(string) string) {
	d := parser.New(chatExtensions)
	d.Set(text)
	var out strings.Builder
	literals := chatLiterals{prefix: literalPrefix(text)}
	cursor := 0
	protect := func(from, to int) {
		if from < cursor || to <= from {
			return
		}
		out.WriteString(text[cursor:from])
		out.WriteString(literals.hold(text[from:to]))
		cursor = to
	}
	for i := 1; i < d.Len(); i++ {
		b := d.Block(i)
		switch b.Kind {
		case parser.CodeBlock, parser.MathBlock:
			protect(b.Start, b.End)
		case parser.Paragraph, parser.Heading, parser.TableCell:
			for _, in := range d.Inlines(i) {
				switch in.Kind {
				case parser.Code, parser.Math, parser.Image:
					protect(in.Start, in.End)
				case parser.Link:
					before := text[max(0, in.Start-5):in.Start]
					if !in.Auto || !strings.EqualFold(before, "[url]") && !strings.EqualFold(before, "[url=") {
						protect(in.Start, in.End)
					}
				}
			}
		}
	}
	out.WriteString(text[cursor:])
	source := out.String()
	if chatBBCode.MatchString(source) {
		restore := literals.replacer()
		source = chatBBCode.ReplaceAllStringFunc(source, func(raw string) string {
			body := restore.Replace(raw[6 : len(raw)-7])
			code := richtext.NewText(body).FormatParagraphs(0, len([]rune(body)), func(p *richtext.ParagraphStyle) { p.CodeBlock = true })
			return "\n" + literals.hold(code.Markdown()) + "\n"
		})
	}
	return source, literals.replacer().Replace
}

func chatDialect(text string) string {
	text = chatBBLink.ReplaceAllStringFunc(text, func(raw string) string {
		m := chatBBLink.FindStringSubmatch(raw)
		u := m[1]
		if u == "" {
			u = m[2]
		}
		if link := chatURL(u); link != "" {
			return "[" + m[2] + "](" + strings.NewReplacer("(", "%28", ")", "%29").Replace(link) + ")"
		}
		return raw
	})
	text = chatBBTag.ReplaceAllStringFunc(text, func(raw string) string {
		m := chatBBTag.FindStringSubmatch(raw)
		closing := m[1] != ""
		switch tag := strings.ToLower(m[2]); tag {
		case "b":
			return "**"
		case "i":
			return "*"
		case "s", "strike":
			return "~~"
		case "u":
			return "++"
		case "spoiler":
			return "||"
		case "hr":
			return "\n---\n"
		case "quote":
			if !closing {
				return "> "
			}
		case "*":
			return "\n- "
		case "left", "right", "center":
			if closing {
				return "\n:::\n"
			}
			return "\n:::" + tag + "\n"
		}
		return ""
	})
	text = strings.ReplaceAll(text, "<", "&lt;")
	return chatInline.ReplaceAllStringFunc(text, func(raw string) string {
		switch {
		case strings.HasPrefix(raw, "++"):
			return "<u>" + raw[2:len(raw)-2] + "</u>"
		case strings.HasPrefix(raw, "=="):
			return "<mark>" + raw[2:len(raw)-2] + "</mark>"
		case raw[0] == '^':
			return "<sup>" + raw[1:len(raw)-1] + "</sup>"
		case raw[0] == '~' && raw != "~~":
			return "<sub>" + raw[1:len(raw)-1] + "</sub>"
		}
		return raw
	})
}

func oversizedChatText(text string) bool {
	const maxRunes = 16384
	return len(text) > maxRunes && utf8.RuneCountInString(text) > maxRunes
}

func renderChatText(text string) {
	if text == "" {
		return
	}
	plain := !strings.ContainsAny(text, "\n*_~^+=[]|`#>$<\\&:") && !strings.Contains(text, "www.") && !strings.HasPrefix(text, "-") && (text[0] < '0' || text[0] > '9')
	if plain || oversizedChatText(text) {
		ui.Text(text).Selectable().Style(s.FontSize(13), s.LineHeight(1.45))
		return
	}
	protected, restore := protectChatLiterals(text)
	renderMessageMarkdown(protected, restore, openChatLink)
}

func renderMessageMarkdown(protected string, restore func(string) string, openLink func(string)) {
	source := chatDialect(protected)
	styled := welcomeTag.MatchString(source)
	var style welcomeStyle
	last := 0
	styleAt := func(start int) welcomeStyle {
		if styled {
			style.scan(source[last:start], nil)
			last = start
		}
		return style
	}
	show := func(start, end int, align s.Alignment, initial welcomeStyle) {
		body := strings.TrimSpace(source[start:end])
		if body == "" || styled && strings.TrimSpace(welcomeTag.ReplaceAllString(body, "")) == "" {
			return
		}
		revealed := ui.NewSet[int]()
		view := func() {
			id := 0
			md := chatSpoiler.ReplaceAllStringFunc(body, func(raw string) string {
				id++
				if revealed.Has(id) {
					return raw[2 : len(raw)-2]
				}
				return "[" + locales.FormatReveal() + "](reveal:" + strconv.Itoa(id) + ")"
			})
			opts := &markdown.Options{
				Extensions: chatExtensions, PreserveLineBreaks: true, WrapCode: true,
				Theme: &markdown.Theme{FontSize: 13, LineHeight: 1.45, BlockSpacing: 0.32},
				OnLink: func(dest string) bool {
					if n, ok := strings.CutPrefix(dest, "reveal:"); ok {
						if i, err := strconv.Atoi(n); err == nil && i > 0 && i <= id {
							revealed.Add(i)
						}
					} else {
						openLink(dest)
					}
					return true
				},
			}
			if styled {
				opts.Block = styledBlocks(initial, align, opts.OnLink)
			}
			markdown.View(restore(md), opts).Style(s.Width(s.Fill), s.TextAlign(align))
		}
		if chatSpoiler.MatchString(body) {
			ui.Dynamic(view)
		} else {
			view()
		}
	}
	cursor := 0
	for _, m := range chatFence.FindAllStringSubmatchIndex(source, -1) {
		show(cursor, m[0], s.Start, styleAt(cursor))
		initial := styleAt(m[6])
		kind := source[m[2]:m[3]]
		switch kind {
		case "details":
			title := locales.FormatDetails()
			if m[4] >= 0 {
				title = restore(source[m[4]:m[5]])
			}
			open := ui.NewSignal(false)
			ui.ButtonBase().Label(title).OnClick(func() { open.Set(!open.Peek()) }).Style(s.Gap(6), s.Align(s.Center), s.AlignSelf(s.Start), s.Padding(4)).Children(func() {
				ui.Icon(iconChevronRight).Style(s.FontSize(13), chevronMotion, s.When(open, s.Rotate(90)))
				ui.Text(title).Style(s.FontWeight(s.Semibold), s.FontSize(13))
			})
			ui.Show(open, func() { show(m[6], m[7], s.Start, initial) })
		case "center":
			show(m[6], m[7], s.Center, initial)
		case "right":
			show(m[6], m[7], s.End, initial)
		default:
			show(m[6], m[7], s.Start, initial)
		}
		cursor = m[1]
	}
	show(cursor, len(source), s.Start, styleAt(cursor))
}
