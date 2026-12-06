package desktop

import (
	"slices"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/storage"
)

func (w *Window) renderServerRail(c *ui.Context, p palette) {
	t := c.Theme()

	ui.Column(c).
		Width(64).
		FillHeight().
		Shrink(0).
		Background(p.railBackground).
		BorderWidth(0, 1, 0, 0).
		BorderColor(p.subtleBorder).
		Padding(14, 0).
		AlignItems(ui.Center).
		Gap(10).
		Children(func() {
			ui.Scroll(c).Grow(1).FillWidth().Children(func() {
				ui.Column(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
					for i := range w.savedBookmarks {
						bm := w.savedBookmarks[i]
						w.renderBookmarkButton(c, bm, t)
					}
				})
			})

			ui.Divider(c).Width(28)

			addBtn := ui.Button(c.Key("add-server"), "").
				Size(40, 40).
				Radius(12).
				Center().
				Label("连接服务器").
				Tooltip("连接服务器").
				Children(func() {
					ui.Icon(c, iconPlus).FontSize(18)
				})
			if addBtn.Clicked() {
				w.openConnectDialog(nil)
			}
		})
}

func (w *Window) renderBookmarkButton(c *ui.Context, bm storage.Bookmark, t *ui.Theme) {
	active := w.snapshot.BookmarkID != "" && w.snapshot.BookmarkID == bm.ID
	displayName := bm.Name
	if displayName == "" {
		displayName = bm.Address
	}

	ui.Row(c).Key("bm-" + bm.ID).FillWidth().AlignItems(ui.Center).Children(func() {
		indicatorColor := ui.Color{}
		if active {
			indicatorColor = t.Accent
		}
		ui.Box(c).Width(3).Height(22).Radius(2).Background(indicatorColor)
		ui.Spacer(c)

		btn := ui.Button(c, "").
			Size(40, 40).
			Radius(12).
			Padding(0).
			Center().
			Label(displayName).
			Tooltip(displayName + " (" + bm.Address + ")").
			Children(func() {
				ui.Avatar(c, displayName, nil).FontSize(14)
			})
		if active && w.snapshot.Status == ts.StatusConnected {
			btn.Border(2, t.Success)
		} else if active {
			btn.Border(2, t.Accent)
		}

		if btn.Clicked() {
			w.connectBookmark(bm)
		}
		btn.ContextMenu(func(m *ui.Menu) {
			if m.Item("连接").Chosen() {
				w.connectBookmark(bm)
			}
			if m.Item("编辑书签").Chosen() {
				copyBM := bm
				w.openConnectDialog(&copyBM)
			}
			m.Separator()
			if m.Item("删除书签").Chosen() {
				w.deleteBookmark(bm.ID)
			}
		})

		ui.Spacer(c)
		ui.Box(c).Width(3)
	})
}

func (w *Window) deleteBookmark(id string) {
	next := slices.DeleteFunc(slices.Clone(w.savedBookmarks), func(b storage.Bookmark) bool {
		return b.ID == id
	})
	w.saveBookmarks(next)
}
