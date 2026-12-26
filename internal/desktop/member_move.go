package desktop

import (
	"cmp"
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

type memberDrag struct {
	source        treeNodeKey
	commonChannel ts.ChannelID
	members       []teamspeak.MemberTarget
}

type channelMove struct {
	generation uint64
	channelID  ts.ChannelID
	name       string
	members    []teamspeak.MemberTarget
}

func (w *Window) bindMemberDrag(tree *ui.TreeElement[treeNodeKey, treeNodeKey]) {
	selection := w.treeSelection
	cursor := ui.NewSignal(treeNodeKey{})
	clearSelection := func() {
		selection.Clear()
		cursor.Set(treeNodeKey{})
	}
	tree.OnPressOutside(clearSelection).OnPointer(func(ev ui.PointerEvent) {
		if ev.Kind == ui.PointerPress && ev.Button == 0 {
			clearSelection()
		}
	})
	// MyGo keeps its Shift anchor after the set and cursor are cleared.
	// Let the first Shift-click establish a new anchor as a single click.
	startingRange := false
	tree.ObserveInput(func(ev ui.InputEvent) {
		if ev.Kind == ui.InputPointerDown && ev.Button == 0 && ev.Mods&ui.Shift != 0 && selection.PeekLen() == 0 {
			startingRange = true
			cursor.Set(treeNodeKey{})
			tree.SelectMany(nil)
		}
	}).OnPressInside(func() {
		if !startingRange {
			return
		}
		startingRange = false
		tree.SelectMany(selection)
		if key := cursor.Peek(); key.kind != treeNodeNone {
			selection.Add(key)
		}
	})
	tree.OnKey(func(ev ui.KeyEvent) bool {
		switch ev.Key {
		case ui.KeyUp, ui.KeyDown, ui.KeyHome, ui.KeyEnd, ui.KeyPageUp, ui.KeyPageDown:
			return ev.Mods == ui.Shift && selection.PeekLen() == 0
		}
		return false
	})
	tree.Select(cursor).SelectMany(selection).OnChange(func() {
		if selection.PeekLen() < 2 {
			return
		}
		for _, key := range selection.PeekKeys() {
			if key.kind != treeNodeMember {
				selection.Delete(key)
			}
		}
	})
	// Let the tree hold a multi-selection on press. Only the member content
	// starts a drag; a channel or the row's indentation never does.
	tree.DragRows(func([]int) any { return nil })
}

func (w *Window) newMemberDrag(source treeNodeKey) *memberDrag {
	snap := w.snapshot.Peek()
	if snap.Status != ts.StatusConnected || snap.Reconnecting || source.uid == "" || !w.treeSelection.PeekHas(source) {
		return nil
	}
	hidden := make(map[ts.ChannelID]bool)
	commonChannel := source.channelID
	targets := make([]teamspeak.MemberTarget, 0, w.treeSelection.PeekLen())
	for _, key := range w.treeSelection.PeekKeys() {
		if key.kind != treeNodeMember || key.uid == "" {
			continue
		}
		if _, checked := hidden[key.channelID]; !checked {
			hidden[key.channelID] = slices.ContainsFunc(snap.View.Path(key.channelID), func(ch ts.Channel) bool {
				return !w.treeExpanded.PeekHas(treeNodeKey{kind: treeNodeChannel, channelID: ch.ID})
			})
		}
		if hidden[key.channelID] {
			continue
		}
		if key.channelID != source.channelID {
			commonChannel = 0
		}
		targets = append(targets, teamspeak.MemberTarget{
			Generation: snap.SessionGen, Session: snap.ConnectionID,
			ID: key.clientID, UID: key.uid, FromChannel: key.channelID,
		})
	}
	if hidden[source.channelID] {
		return nil
	}
	slices.SortFunc(targets, func(a, b teamspeak.MemberTarget) int { return cmp.Compare(a.ID, b.ID) })
	return &memberDrag{source: source, commonChannel: commonChannel, members: targets}
}

func (w *Window) memberDragSource(row ui.Element, source treeNodeKey) {
	row.DragFrom(func() any {
		drag := w.newMemberDrag(source)
		if drag == nil {
			return nil
		}
		w.memberDrag.Set(drag)
		return drag
	}).OnDragging(func(active bool) {
		if !active {
			w.memberDrag.Set(nil)
		}
	})

	// The tree clips the extra rows in place, but MyGo's translucent drag
	// copy paints the source without its parent's clip.
	isSource := func() bool {
		drag := w.memberDrag.Get()
		return drag != nil && drag.source == source
	}
	row.Style(s.When(isSource, s.Background(s.Palette.SurfacePressed)))
	ui.Show(isSource, func() {
		const pitch = memberRowHeight + treeRowGap
		targets := w.memberDrag.Peek().members
		anchor := slices.IndexFunc(targets, func(m teamspeak.MemberTarget) bool { return m.ID == source.clientID })
		limit := int(ui.Current().Size().Peek().Height/pitch) + 1
		for i := max(0, anchor-limit); i < min(len(targets), anchor+limit+1); i++ {
			if i == anchor {
				continue
			}
			ui.Row().IgnoreInput(true).AccessHidden(true).Style(
				memberRowStyle, s.Background(s.Palette.SurfacePressed),
				s.Position(s.Absolute), s.Top(float32((i-anchor)*pitch-treeRowBorder)), s.Left(-treeRowBorder), s.Right(-treeRowBorder),
			).Children(func() { w.renderMemberContent(targets[i].ID) })
		}
	})
}

func (w *Window) bindChannelDrop(row ui.Element, channel func() ts.Channel) {
	over := ui.NewSignal(false)
	row.Style(s.When(over, s.BorderColor(s.Palette.Accent), s.Background(colorActiveChannelFill)))
	row.OnDropOperation(func(drag *memberDrag, _ transfer.Offer) transfer.Operation {
		snap, id := w.snapshot.Peek(), channel().ID
		first := drag.members[0]
		if id == 0 || id == drag.commonChannel || snap.Status != ts.StatusConnected || snap.Reconnecting ||
			first.Generation != snap.SessionGen || first.Session != snap.ConnectionID {
			return transfer.None
		}
		return transfer.Move
	}).OnDragOver(func(_ *memberDrag, in bool) { over.Set(in) }).
		OnDrop(func(drag *memberDrag, _ ui.Point) {
			ch := channel()
			members := slices.DeleteFunc(drag.members, func(m teamspeak.MemberTarget) bool { return m.FromChannel == ch.ID })
			if len(members) == 1 && members[0].ID == w.snapshot.Peek().SelfID {
				w.requestJoinChannel(ch)
			} else if len(members) > 0 {
				w.requestChannelMove(ch, members)
			}
		})
}

func (w *Window) requestJoinChannel(ch ts.Channel) {
	if ch.ID != w.snapshot.Peek().SelfChannelID {
		w.requestChannelMove(ch, nil)
	}
}

func (w *Window) requestChannelMove(ch ts.Channel, members []teamspeak.MemberTarget) {
	snap := w.snapshot.Peek()
	if snap.Status != ts.StatusConnected || snap.Reconnecting || ch.ID == 0 {
		return
	}
	move := &channelMove{generation: snap.SessionGen, channelID: ch.ID, name: ch.Name, members: members}
	if ch.HasPassword {
		w.closeDialogs()
		w.passwordPrompt.Set(move)
		return
	}
	w.moveToChannel(move, "")
}

func (w *Window) moveToChannel(move *channelMove, password string) {
	ctx := w.mediaCtx
	go func() {
		if len(move.members) == 0 {
			w.notifyError(locales.MoveFailed(), w.service.MoveToChannel(ctx, move.generation, move.channelID, password))
			return
		}
		w.notifyError(locales.MoveMembersFailed(), w.service.MoveMembers(ctx, move.members, move.channelID, password))
	}()
}
