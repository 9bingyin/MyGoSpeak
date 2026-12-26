package desktop

import (
	"context"
	"image/color"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/errcode"

	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type memberMoveCall struct {
	members  []teamspeak.MemberTarget
	channel  ts.ChannelID
	password string
}

func TestMoveMembersFailure(t *testing.T) {
	for _, cause := range []error{errcode.PermissionsClientInsufficient, context.DeadlineExceeded} {
		svc := newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected})
		svc.moveMembers = func([]teamspeak.MemberTarget, ts.ChannelID, string) error { return cause }
		w, tt, flush := newTestHarness(t, svc, nil)
		w.requestChannelMove(ts.Channel{ID: 20}, []teamspeak.MemberTarget{{ID: 2, UID: "Alice", FromChannel: 10}})
		want := locales.ErrorDetail(locales.MoveMembersFailed(), cause.Error())
		waitForUI(t, flush, want, func() bool { return tt.HasExactText(want) })
	}
}

func TestMemberRowSelectionSurvivesHover(t *testing.T) {
	for _, dark := range []bool{false, true} {
		w := NewWindow(newFakeSessionService(teamspeak.ServerSnapshot{}), Stores{}, nil)
		defer w.Close()
		member := treeNodeKey{treeNodeMember, 10, 1, "Alice"}
		tt := ui.NewTesterWith(func() {
			tree := ui.TreeBase([]treeNodeKey{member}, func(k treeNodeKey) treeNodeKey { return k }, w.treeChildren, w.renderMemberRow).
				Style(s.Width(240), s.Height(s.Fill))
			w.bindMemberDrag(tree)
			tree.SelectionColor(s.Transparent)
		}, 320, 100, ui.TesterOptions{Dark: dark})
		defer tt.Close()
		inside, outside := ui.Point{X: 160, Y: memberRowHeight / 2}, ui.Point{X: 160, Y: 80}
		pixel := func() color.RGBA {
			return tt.Image().RGBAAt(int(inside.X), int(inside.Y))
		}
		tt.MoveTo(outside)
		idle := pixel()
		tt.MoveTo(inside)
		hover := pixel()
		tt.Press(inside, 0)
		pressed := pixel()
		tt.Release(inside)
		clicked := pixel()
		tt.MoveTo(outside)
		selected := pixel()
		tt.MoveTo(inside)
		if again := pixel(); clicked != selected || again != selected {
			t.Fatalf("dark=%v: selected background changed on hover: %x → %x → %x", dark, clicked, selected, again)
		}
		if hover == idle || selected == hover || pressed == selected {
			t.Fatalf("dark=%v: indistinct member states: idle=%x hover=%x pressed=%x selected=%x", dark, idle, hover, pressed, selected)
		}
		tt.ClickAt(ui.Point{X: 280, Y: 50})
		if w.treeSelection.PeekLen() != 0 || pixel() != idle {
			t.Fatalf("dark=%v: clicking outside the tree left the member highlighted", dark)
		}
	}
}

func TestMemberDrag(t *testing.T) {
	snap := teamspeak.ServerSnapshot{Status: ts.StatusConnected, SessionGen: 7, ConnectionID: 8, SelfID: 1, SelfChannelID: 10}
	svc := newFakeSessionService(snap)
	moves := make(chan memberMoveCall, 4)
	svc.moveMembers = func(members []teamspeak.MemberTarget, channel ts.ChannelID, password string) error {
		moves <- memberMoveCall{members, channel, password}
		return nil
	}
	var post func(func())
	w := NewWindow(svc, Stores{}, func(fn func()) { post(fn) })
	channels := []treeNodeKey{{kind: treeNodeChannel, channelID: 10}, {kind: treeNodeChannel, channelID: 20}, {kind: treeNodeChannel, channelID: 30}}
	w.treeExpanded.Replace(channels...)
	members := map[ts.ChannelID][]treeNodeKey{
		10: {{treeNodeMember, 10, 1, "Self"}, {treeNodeMember, 10, 2, "Alice"}, {treeNodeMember, 10, 3, "Bob"}, {treeNodeMember, 10, 4, "Carol"}},
		20: {{treeNodeMember, 20, 5, "Dave"}},
	}
	names := map[ts.ChannelID]string{10: "Lobby", 20: "Games", 30: "Locked"}
	want := make(map[ts.ClientID]teamspeak.MemberTarget)
	for channel, rows := range members {
		for _, row := range rows {
			want[row.clientID] = teamspeak.MemberTarget{Generation: 7, Session: 8, ID: row.clientID, UID: row.uid, FromChannel: channel}
		}
	}
	tt := ui.NewTester(func() {
		post = ui.Current().Post
		w.setupGlass()
		tree := ui.TreeBase(channels, func(k treeNodeKey) treeNodeKey { return k }, func(k treeNodeKey) []treeNodeKey {
			if k.kind == treeNodeChannel {
				return members[k.channelID]
			}
			return nil
		}, func(k treeNodeKey, r ui.TreeRow) {
			if k.kind == treeNodeMember {
				r.Element().Label(string(k.uid))
				w.renderMemberRow(k, r)
				return
			}
			row := treeContentRow(r).Style(s.Height(36))
			ch := ts.Channel{ID: k.channelID, Name: names[k.channelID], HasPassword: k.channelID == 30}
			w.bindChannelDrop(row, func() ts.Channel { return ch })
			row.Children(func() { ui.Text(ch.Name) })
		}).Expanded(w.treeExpanded).Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(8, 12), s.Gap(treeRowGap))
		w.bindMemberDrag(tree)
		w.renderChannelPasswordModal()
	}, 640, 480)
	defer tt.Close()
	defer w.Close()
	at := func(label string) ui.Point {
		t.Helper()
		r, ok := tt.Find(label)
		if !ok {
			t.Fatalf("missing row %s", label)
		}
		return r.Center()
	}
	click := func(label string, mods ui.Modifiers) {
		p := at(label)
		tt.Press(p, mods)
		tt.Release(p)
	}
	expect := func(channel ts.ChannelID, password string, ids ...ts.ClientID) {
		t.Helper()
		select {
		case call := <-moves:
			if call.channel != channel || call.password != password || len(call.members) != len(ids) {
				t.Fatalf("unexpected move %+v", call)
			}
			for i, id := range ids {
				if call.members[i] != want[id] {
					t.Fatalf("member %d: got %+v, want %+v", i, call.members[i], want[id])
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("no move for %v, selection %v", ids, w.treeSelection.PeekKeys())
		}
	}
	tt.Drag(at("Alice"), at("Lobby"))
	tt.Drag(at("Alice"), at("Games"))
	expect(20, "", 2)
	click("Alice", 0)
	click("Carol", ui.Cmd)
	click("Bob", ui.Cmd)
	click("Bob", ui.Cmd)
	// Drag into empty space so the preview is the only thing painted there.
	p := ui.Point{X: 320, Y: 420}
	before := tt.Image()
	tt.Press(at("Carol"), 0)
	tt.MoveTo(p)
	preview := tt.Image()
	tt.MoveTo(at("Games"))
	tt.Key(0, ui.KeyEscape)
	tt.Release(at("Games"))
	after := tt.Image()
	for _, y := range []int{int(p.Y), int(p.Y) - memberRowHeight - treeRowGap} {
		x := int(p.X)
		if preview.RGBAAt(x, y) == before.RGBAAt(x, y) || after.RGBAAt(x, y) != before.RGBAAt(x, y) {
			t.Fatalf("preview row at y=%d missing or not cleared by Escape", y)
		}
	}
	tt.Drag(at("Carol"), at("Games"))
	expect(20, "", 2, 4)
	tt.ClickAt(p)
	if w.treeSelection.PeekLen() != 0 {
		t.Fatal("clicking the empty tree background kept the multi-selection")
	}
	alice, _ := tt.Find("Alice")
	for _, blank := range []ui.Point{
		{X: alice.X + 4, Y: alice.Center().Y},
		{X: alice.Center().X, Y: alice.Y + alice.H + treeRowGap/2},
	} {
		click("Carol", 0)
		tt.ClickAt(blank)
		if keys := w.treeSelection.PeekKeys(); len(keys) != 0 {
			t.Fatalf("clicking blank space at %v selected %v", blank, keys)
		}
	}
	click("Alice", 0)
	tt.ClickAt(p)
	tt.Key(ui.Shift, ui.KeyDown)
	if keys := w.treeSelection.PeekKeys(); len(keys) != 0 {
		t.Fatalf("Shift+Down extended a cleared selection: %v", keys)
	}
	click("Carol", ui.Shift)
	if w.treeSelection.PeekLen() != 1 || !w.treeSelection.PeekHas(members[10][3]) {
		t.Fatalf("Shift-click reused the cleared anchor: %v", w.treeSelection.PeekKeys())
	}
	tt.Key(ui.Shift, ui.KeyUp)
	tt.Drag(at("Carol"), at("Games"))
	expect(20, "", 3, 4)
	click("Games", 0)
	tt.Key(0, ui.KeySpace)
	if !w.treeSelection.PeekHas(channels[1]) {
		t.Fatal("Space was treated as a click on the tree background")
	}
	tt.ClickAt(p)
	tt.Key(0, ui.KeyDown)
	if !w.treeSelection.PeekHas(channels[0]) {
		t.Fatal("keyboard navigation resumed from the cleared channel")
	}
	click("Alice", 0)
	click("Carol", ui.Cmd)
	click("Dave", ui.Cmd|ui.Shift)
	tt.Drag(at("Dave"), at("Games"))
	expect(20, "", 2, 4)
	click("Alice", 0)
	click("Dave", ui.Shift)
	tt.Drag(at("Bob"), at("Games"))
	expect(20, "", 2, 3, 4)
	tt.Drag(at("Alice"), at("Locked"))
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("移动成员到“Locked”") {
		t.Fatal("missing password dialog")
	}
	tt.Type("secret")
	if err := tt.Click("移动成员"); err != nil {
		t.Fatal(err)
	}
	expect(30, "secret", 2, 3, 4, 5)
	tt.Advance(300 * time.Millisecond)
	tt.Drag(at("Self"), at("Games"))
	waitForUI(t, tt.Frame, "self move", func() bool { return w.snapshot.Peek().SelfChannelID == 20 })
}
