package desktop

import (
	"errors"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/teamspeak"
)

func TestChatFormatSend(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1})
	w, tt, flush := newTestHarness(t, svc, nil)
	if err := tt.Focus("发送消息"); err != nil {
		t.Fatal(err)
	}
	tt.Type("集合")
	tt.Key(ui.Cmd, ui.KeyA)
	if err := tt.Click("加粗"); err != nil {
		t.Fatal(err)
	}
	if !w.composer.Text().AttributesAt(0).Bold() || w.composer.Text().String() != "集合" {
		t.Fatal("formatting should not insert markup into the editor")
	}
	tt.Key(0, ui.KeyRight)
	tt.Key(ui.Cmd, ui.KeyB)
	tt.Key(ui.Shift, ui.KeyEnter)
	tt.Compose("ba", 2)
	tt.Key(0, ui.KeyEnter)
	tt.Type("八点")
	flush()
	if len(svc.sentMessages) != 0 {
		t.Fatal("Shift+Enter sent a message")
	}
	tt.Key(0, ui.KeyEnter)
	select {
	case <-svc.sentCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Enter did not send")
	}
	flush()
	if got := svc.sentMessages[0].body; got != "**集合**\n八点" || w.composer.Text().Len() != 0 {
		t.Fatalf("sent %q, draft %q", got, w.composer.Text().String())
	}
}

func TestChatFormatLinkAndRetry(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 1})
	svc.sendErr = errors.New("offline")
	w, tt, flush := newTestHarness(t, svc, nil)
	if err := tt.Focus("发送消息"); err != nil {
		t.Fatal(err)
	}
	tt.Type("文档")
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Advance(300 * time.Millisecond)
	tt.Type("file:///example")
	if !tt.HasText("请输入有效") {
		t.Fatalf("invalid URL was accepted: %v", tt.Texts())
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("https://example.org")
	tt.Key(0, ui.KeyEnter)
	tt.Advance(300 * time.Millisecond)
	want := "[文档](https://example.org)"
	if got := chatMarkdown(w.composer.Text()); got != want {
		t.Fatalf("link: %q", got)
	}
	if err := tt.Click("发送"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-svc.sendFailedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("no send")
	}
	waitForUI(t, flush, "formatted draft", func() bool { return chatMarkdown(w.composer.Text()) == want })
}

func TestChatFormatPreview(t *testing.T) {
	svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected})
	w, tt, _ := newTestHarness(t, svc, nil)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
		tt.Advance(300 * time.Millisecond)
	}
	click("更多格式")
	click("预览消息")
	click("更多格式")
	click("高亮")
	tt.Type("集合")
	tt.Type("地点")
	if got := chatMarkdown(w.composer.Text()); got != "==集合地点==" {
		t.Fatalf("mark stopped during typing: %q", got)
	}
	click("更多格式")
	click("高亮")
	tt.Type("：||大厅||")
	if !tt.HasText("点击查看剧透") {
		t.Fatalf("missing preview: %v", tt.Texts())
	}
	tt.Key(ui.Cmd, ui.KeyA)
	click("更多格式")
	click("表格")
	if got := chatMarkdown(w.composer.Text()); !strings.Contains(got, "| --- | --- |") {
		t.Fatalf("table: %q", got)
	}
	tt.Key(ui.Cmd, ui.KeyZ)
	if got := chatMarkdown(w.composer.Text()); got != "==集合地点==：||大厅||" {
		t.Fatalf("undo: %q", got)
	}
}

func TestChatFormatBlocks(t *testing.T) {
	doc := richtext.NewDocument(richtext.NewText("第一行\n第二行"))
	doc.SetSelection(doc.Text().Len(), 0)
	wrapChatSelection(doc, "> [!TIP]\n> ", "")
	if got := chatMarkdown(doc.Text()); got != "> [!TIP]\n> 第一行\n> 第二行" {
		t.Fatalf("tip: %q", got)
	}
	doc.Undo()
	doc.SetSelection(3, 3)
	insertChatFootnote(doc)
	doc.InsertText("注释")
	if got := chatMarkdown(doc.Text()); got != "第一行[^1]\n第二行\n\n[^1]: 注释" {
		t.Fatalf("note: %q", got)
	}
}

func TestChatFormatDialect(t *testing.T) {
	for _, mark := range []string{"==", "||", "^", "~", "$"} {
		d := richtext.NewDocument(richtext.NewText("内容"))
		d.SetSelection(0, 2)
		toggleChatMark(d, mark)
		if got := chatMarkdown(d.Text()); got != mark+"内容"+mark {
			t.Errorf("%s: %q", mark, got)
		}
	}
	for _, tc := range []struct{ input, want string }{
		{"++内容++ ==高亮== 2^3^ H~2~O", "<u>内容</u> <mark>高亮</mark> 2<sup>3</sup> H<sub>2</sub>O"},
		{"[b]粗体[/b] [url]https://example.org[/url]", "**粗体** [https://example.org](https://example.org)"},
		{"`++内容++` [url=https://example.org]查看[/url]", "`++内容++` [查看](https://example.org)"},
		{"[code][b]++内容++[/b][/code]", "\n```\n[b]++内容++[/b]\n```\n"},
		{"<b>普通</b>", "&lt;b>普通&lt;/b>"},
		{"```go\n[b]++内容++[/b]\n```", "```go\n[b]++内容++[/b]\n```"},
	} {
		src, restore := protectChatLiterals(tc.input)
		if got := restore(chatDialect(src)); got != tc.want {
			t.Errorf("%s: %q", tc.input, got)
		}
	}
	for _, raw := range []string{"a\n\nb", "---", "[url]https://example.org[/url]", ":::details 内容\n正文\n:::"} {
		if got := chatMarkdown(richtext.NewText(raw)); got != raw {
			t.Errorf("plain %q became %q", raw, got)
		}
	}
	const image = "[img]ts3image://a.png?channel=1[/img]"
	for _, code := range []string{"`" + image + "`", "[code]" + image + "[/code]", "```\n" + image + "\n```"} {
		src, _ := protectChatLiterals(code + "\n" + image)
		if got := len(channelPicture.FindAllStringIndex(src, -1)); got != 1 {
			t.Errorf("%q: %d channel downloads", code, got)
		}
	}
	d := richtext.NewDocument(richtext.NewText("中文\n第二行"))
	d.SetSelection(0, 2)
	d.ToggleUnderline()
	if got := chatMarkdown(d.Text()); got != "++中文++\n第二行" {
		t.Fatalf("underlined paragraph: %q", got)
	}
	for _, md := range []string{"# 标题", "> 引用", "1. 示例\n2. 列表", "- [x] 任务", "```go\nfmt.Println()\n\nreturn\n```"} {
		if got := chatMarkdown(richtext.ParseMarkdown(md)); got != md {
			t.Errorf("%q became %q", md, got)
		}
	}
}

func TestChatFormatReveal(t *testing.T) {
	tt := ui.NewTester(func() {
		ui.Column().Style(s.Width(s.Fill)).Children(func() {
			renderChatText("||隐藏的答案||\n:::details 更多内容\n**展开的文字**\n:::\n[无效](file:///tmp/a) [正常](https://example.org)")
		})
	}, 540, 300)
	defer tt.Close()
	if tt.HasText("隐藏的答案") || tt.HasText("展开的文字") {
		t.Fatal("hidden content visible before click")
	}
	if err := tt.Click("更多内容"); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"点击查看剧透", "无效", "正常"} {
		link, ok := tt.AccessByRole(ui.RoleLink, label)
		if !ok {
			t.Fatalf("no link %q: %v", label, tt.Texts())
		}
		tt.ClickAt(link.Bounds.Center())
	}
	if !tt.HasText("隐藏的答案") || !tt.HasText("展开的文字") {
		t.Fatalf("missing content: %v", tt.Texts())
	}
	if got := strings.Join(tt.OpenedURLs(), ","); got != "https://example.org" {
		t.Fatalf("opened %q", got)
	}
}
