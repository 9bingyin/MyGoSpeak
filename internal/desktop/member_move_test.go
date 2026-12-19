package desktop

import (
	"context"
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
		}).Expanded(w.treeExpanded).Style(s.Width(s.Fill), s.Height(s.Fill))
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
