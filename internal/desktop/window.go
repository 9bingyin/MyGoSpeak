package desktop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/command"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

const (
	defaultSidebarWidth   float32 = 256
	defaultInspectorWidth float32 = 276
	topBarHeight          float32 = 52
)

// Service defines the TeamSpeak session operations consumed by the desktop UI.
type Service interface {
	Snapshot() teamspeak.ServerSnapshot
	Connect(ctx context.Context, params teamspeak.ConnectParams) error
	Reconnect(ctx context.Context) error
	Disconnect(ctx context.Context) error
	MoveToChannel(ctx context.Context, sessionGen uint64, channelID ts.ChannelID, password string) error
	SendMessage(ctx context.Context, sessionGen uint64, target ts.TextMessageTarget, peerID ts.ClientID, message string) error
	SetMicrophoneMuted(ctx context.Context, muted bool) error
	SetSpeakerMuted(ctx context.Context, muted bool) error
	ChannelDetails(ctx context.Context, sessionGen uint64, channelID ts.ChannelID) (ts.Channel, error)
	OnChange(fn func(teamspeak.ServerSnapshot)) func()
}

// AudioSettingsService exposes live audio device enumeration, DSP settings, diagnostics, and app audio capture.
type AudioSettingsService interface {
	InputDevices() ([]audioengine.Device, error)
	OutputDevices() ([]audioengine.Device, error)
	Settings() storage.AudioSettings
	ApplySettings(settings storage.AudioSettings) error
	Stats() (audioengine.Stats, error)
	AudioApps() ([]audioengine.AudioApp, error)
	StartAppAudio(appID string) error
	StopAppAudio() error
	SetAppAudioVolume(volume float64) error
	AppAudioState() (string, float64)
	SetAppAudioCallback(fn func(activeID string))
}

type treeNodeKind uint8

const (
	treeNodeNone treeNodeKind = iota
	treeNodeChannel
	treeNodeMember
)

type treeNodeKey struct {
	kind      treeNodeKind
	channelID ts.ChannelID
	clientID  ts.ClientID
}

type detailTargetKind uint8

const (
	detailTargetServer detailTargetKind = iota
	detailTargetChannel
	detailTargetMember
)

type connectFormState struct {
	open           bool
	editingID      string
	name           string
	address        string
	nickname       string
	serverPassword string
	defaultChannel string
	saveBookmark   bool
	connectNow     bool
}

type passwordPromptState struct {
	open        bool
	sessionGen  uint64
	channelID   ts.ChannelID
	channelName string
	password    string
}

type deleteBookmarkState struct {
	open         bool
	bookmarkID   string
	bookmarkName string
}

type deviceOption struct {
	id    string
	label string
}

type audioSettingsModalState struct {
	open                bool
	loadGen             uint64
	inputOptions        []deviceOption
	outputOptions       []deviceOption
	inputLabels         []string
	outputLabels        []string
	selectedInputLabel  string
	selectedOutputLabel string
	noiseSuppression    bool
	echoCancellation    bool
	autoLeveling        bool
	stats               audioengine.Stats
	hasStats            bool
}

type appAudioPopoverState struct {
	open       bool
	loading    bool
	busy       bool
	loadGen    uint64
	opGen      uint64
	loadError  string
	apps       []audioengine.AudioApp
	activeID   string
	activeName string
	volume     float64
}

type inspectorState struct {
	kind           detailTargetKind
	sessionGen     uint64
	channelID      ts.ChannelID
	clientID       ts.ClientID
	loadingChannel ts.ChannelID
	loadError      string
	channelCache   map[ts.ChannelID]ts.Channel
}

type pendingToast struct {
	title string
	kind  string
}

type palette struct {
	sidebarBg         ui.Color
	contentBg         ui.Color
	inspectorBg       ui.Color
	elevatedBg        ui.Color
	hairline          ui.Color
	activeChannelFill ui.Color
	rowSelectFill     ui.Color
	dangerSurface     ui.Color
	warningSurface    ui.Color
	composerBg        ui.Color
}

func makePalette(t *ui.Theme) palette {
	if t.Dark {
		return palette{
			sidebarBg:         t.Background.MixOklab(t.Surface, 0.55),
			contentBg:         t.Background,
			inspectorBg:       t.Background.MixOklab(t.Surface, 0.45),
			elevatedBg:        t.Surface.MixOklab(t.Background, 0.25),
			hairline:          t.Border.Alpha(0.55),
			activeChannelFill: t.Accent.Alpha(0.16),
			rowSelectFill:     t.Text.Alpha(0.08),
			dangerSurface:     t.Danger.Alpha(0.16),
			warningSurface:    t.Warning.Alpha(0.14),
			composerBg:        t.Surface,
		}
	}
	return palette{
		sidebarBg:         t.Background.MixOklab(t.Surface, 0.72),
		contentBg:         t.Background,
		inspectorBg:       t.Background.MixOklab(t.Surface, 0.58),
		elevatedBg:        t.Surface,
		hairline:          t.Border.Alpha(0.65),
		activeChannelFill: t.Accent.Alpha(0.11),
		rowSelectFill:     t.Text.Alpha(0.06),
		dangerSurface:     t.Danger.Alpha(0.12),
		warningSurface:    t.Warning.Alpha(0.12),
		composerBg:        t.Surface,
	}
}

// Window holds the desktop UI state and renders the MyGo native view.
type Window struct {
	service      Service
	bookmarks    *storage.BookmarkStore
	audioService AudioSettingsService
	audioStore   *storage.AudioSettingsStore
	rawDispatch  func(func())

	ctx    context.Context
	cancel context.CancelFunc
	closed atomic.Bool

	unsubscribe func()

	savedBookmarks []storage.Bookmark
	snapshot       teamspeak.ServerSnapshot

	sidebarOpen    bool
	sidebarWidth   float32
	inspectorOpen  bool
	inspectorWidth float32

	treeState       ui.OutlineState[treeNodeKey]
	selectedTreeRow int
	seenChannels    map[ts.ChannelID]bool
	lastSessionGen  uint64
	lastViewRev     uint64
	lastSelfChannel ts.ChannelID
	lastSeenMsgID   uint64

	chatTab        int
	privatePeerID  ts.ClientID
	privatePeer    string
	unreadPrivate  int
	chatList       ui.ListState
	connectLogList ui.ListState
	composerText   string
	composerHandle ui.Handle

	micMuted     bool
	speakerMuted bool

	inspector           inspectorState
	connectForm         connectFormState
	passwordPrompt      passwordPromptState
	deleteConfirm       deleteBookmarkState
	audioModal          audioSettingsModalState
	appAudio            appAudioPopoverState
	appAudioVolTarget   atomic.Uint64
	appAudioVolFlushing atomic.Bool
	paletteState        command.State

	pendingToasts []pendingToast
}

// NewWindow constructs the main desktop Window state and binds to service updates.
func NewWindow(service Service, bookmarks *storage.BookmarkStore, dispatch func(func())) *Window {
	if dispatch == nil {
		dispatch = func(fn func()) { fn() }
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &Window{
		service:         service,
		bookmarks:       bookmarks,
		rawDispatch:     dispatch,
		ctx:             ctx,
		cancel:          cancel,
		sidebarOpen:     true,
		sidebarWidth:    defaultSidebarWidth,
		inspectorWidth:  defaultInspectorWidth,
		selectedTreeRow: -1,
		seenChannels:    make(map[ts.ChannelID]bool),
		chatList: ui.ListState{
			FollowEnd:       true,
			FollowAnimation: &ui.Smooth,
		},
		connectLogList: ui.ListState{
			FollowEnd: true,
		},
		inspector: inspectorState{
			kind:         detailTargetServer,
			channelCache: make(map[ts.ChannelID]ts.Channel),
		},
		appAudio: appAudioPopoverState{
			volume: 0.5,
		},
		paletteState: command.State{
			Label:       "快速跳转",
			Placeholder: "搜索频道、成员、书签或命令…",
			EmptyText:   "没有匹配项",
		},
	}
	w.treeState.List.Selected = &w.selectedTreeRow

	if bookmarks != nil {
		loaded, err := bookmarks.Load()
		if err != nil {
			w.pendingToasts = append(w.pendingToasts, pendingToast{
				title: "读取书签失败：" + err.Error(),
				kind:  "error",
			})
		} else {
			w.savedBookmarks = loaded
		}
	}

	w.applySnapshot(service.Snapshot())
	w.unsubscribe = service.OnChange(func(snap teamspeak.ServerSnapshot) {
		w.dispatch(func() {
			w.applySnapshot(snap)
		})
	})
	return w
}

// SetAudioControls wires optional live audio device and DSP controls into the window.
func (w *Window) SetAudioControls(audio AudioSettingsService, store *storage.AudioSettingsStore) {
	if w.audioService != nil {
		w.audioService.SetAppAudioCallback(nil)
	}
	w.audioService = audio
	w.audioStore = store
	if audio == nil {
		return
	}
	activeID, vol := audio.AppAudioState()
	w.appAudio.activeID = activeID
	w.appAudio.volume = vol
	w.appAudio.activeName = appDisplayName(w.appAudio.apps, activeID, w.appAudio.activeName)
	audio.SetAppAudioCallback(func(nextID string) {
		w.dispatch(func() {
			if w.appAudio.busy {
				return
			}
			w.appAudio.activeID = nextID
			if nextID == "" {
				w.appAudio.activeName = ""
			} else {
				w.appAudio.activeName = appDisplayName(w.appAudio.apps, nextID, w.appAudio.activeName)
			}
		})
	})
}

// Close cancels in-flight UI tasks, drops future updates, and unsubscribes from service updates.
func (w *Window) Close() {
	w.closed.Store(true)
	w.cancel()
	if w.audioService != nil {
		w.audioService.SetAppAudioCallback(nil)
	}
	if w.unsubscribe != nil {
		w.unsubscribe()
		w.unsubscribe = nil
	}
}

func (w *Window) dispatch(fn func()) {
	if w.closed.Load() {
		return
	}
	w.rawDispatch(func() {
		if w.closed.Load() {
			return
		}
		fn()
	})
}

// View renders the Apple HIG native desktop interface for MyGo.
func (w *Window) View(c *ui.Context) {
	c.SetMenuPresentation(ui.PopoverMenus)
	w.flushToasts(c)
	w.handleShortcuts(c)

	p := makePalette(c.Theme())

	renderMainAndInspector := func() {
		if w.inspectorOpen {
			ui.Split(c.Key("content-inspector-split"), &w.inspectorWidth,
				func() { w.renderMainWorkspace(c, p) },
				func() { w.renderInspector(c, p) },
			).SplitSecond().
				SplitReset(defaultInspectorWidth).
				SplitLimits(ui.SplitLimits{
					FirstMin:  380,
					SecondMin: 240,
					SecondMax: 360,
				}).Fill()
			return
		}
		w.renderMainWorkspace(c, p)
	}

	ui.Box(c).Fill().Background(p.contentBg).Children(func() {
		if w.sidebarOpen {
			secondMin := float32(400)
			if w.inspectorOpen {
				secondMin = 380 + 1 + 240
			}
			ui.Split(c.Key("sidebar-main-split"), &w.sidebarWidth,
				func() { w.renderSidebar(c, p) },
				renderMainAndInspector,
			).SplitReset(defaultSidebarWidth).
				SplitLimits(ui.SplitLimits{
					FirstMin:  210,
					FirstMax:  360,
					SecondMin: secondMin,
				}).Fill()
		} else {
			renderMainAndInspector()
		}
	})

	w.renderConnectModal(c)
	w.renderChannelPasswordModal(c)
	w.renderAudioSettingsModal(c)
	w.renderDeleteBookmarkAlert(c)
	w.renderCommandPalette(c)
	w.renderToastViewport(c, p)
}

func (w *Window) flushToasts(c *ui.Context) {
	if len(w.pendingToasts) == 0 {
		return
	}
	for _, item := range w.pendingToasts {
		c.AddToast(ui.Toast{
			Title: item.title,
			Type:  item.kind,
		})
	}
	w.pendingToasts = nil
}

func (w *Window) renderToastViewport(c *ui.Context, p palette) {
	t := c.Theme()
	ui.ToastViewportBase(c, func(viewport ui.Element, toasts []ui.Toast) {
		viewport.Padding(16).AlignItems(ui.End).Gap(8)
		for _, item := range toasts {
			toast := ui.ToastBase(c, item)
			borderColor := p.hairline
			if item.Type == "error" {
				borderColor = t.Danger.Alpha(0.45)
			}
			toast.Root.Row().
				AlignItems(ui.Center).
				Gap(10).
				Padding(10, 14).
				MaxWidth(380).
				Radius(10).
				Background(p.elevatedBg).
				Border(1, borderColor).
				Shadow(0, 8, 24, 0, ui.RGBA(0, 0, 0, 0.16)).
				Transition(ui.ElementTransition{
					Enter: &ui.Motion{Y: 8},
					Exit:  &ui.Motion{Y: 4},
				}).
				Children(func() {
					if item.Type == "error" {
						ui.Icon(c, iconAlert).FontSize(15).TextColor(t.Danger).Shrink(0)
					}
					ui.Text(c, item.Title).FontSize(13).Grow(1)
					toast.CloseButton().
						Size(22, 22).
						Radius(6).
						Center().
						Label("关闭提示").
						Children(func() {
							ui.Icon(c, iconClose).FontSize(12).TextColor(t.TextMuted)
						})
				})
		}
	})
}

func (w *Window) handleShortcuts(c *ui.Context) {
	if w.hasBlockingOverlay() {
		return
	}
	if c.Shortcut(ui.Cmd, ui.KeyN) {
		w.openConnectDialog(nil)
		return
	}
	if c.Shortcut(ui.Cmd, ui.KeyComma) {
		w.openAudioSettings()
		return
	}
	if c.Shortcut(ui.Cmd, ui.KeyI) {
		w.toggleInspector()
		return
	}
	if c.Shortcut(ui.Cmd, ui.KeyB) {
		w.sidebarOpen = !w.sidebarOpen
		return
	}
	if c.FocusTakesText() {
		return
	}
	if c.Shortcut(ui.Cmd, ui.KeyK) {
		w.paletteState.Open = true
		return
	}
	if c.Shortcut(ui.Cmd, ui.KeyM) {
		w.micMuted = !w.micMuted
		w.setMicrophoneMuted(w.micMuted)
		return
	}
	if c.Shortcut(ui.Cmd|ui.Shift, ui.KeyD) {
		w.speakerMuted = !w.speakerMuted
		w.setSpeakerMuted(w.speakerMuted)
		return
	}
}

func (w *Window) hasBlockingOverlay() bool {
	return w.connectForm.open ||
		w.passwordPrompt.open ||
		w.audioModal.open ||
		w.deleteConfirm.open ||
		w.paletteState.Open
}

func (w *Window) renderCommandPalette(c *ui.Context) {
	items := w.buildCommandItems()
	id, chosen := command.Palette(c, &w.paletteState, items)
	if !chosen {
		return
	}
	w.runCommand(id)
}

func (w *Window) buildCommandItems() []command.Item {
	items := make([]command.Item, 0, len(w.savedBookmarks)+16)
	connected := w.snapshot.Status == ts.StatusConnected

	items = append(items,
		command.Item{
			ID:       "action:connect",
			Title:    "连接服务器…",
			Keywords: "connect server bookmark 连接",
			Shortcut: command.Shortcut{Mods: ui.Cmd, Key: ui.KeyN},
		},
		command.Item{
			ID:       "action:audio",
			Title:    "音频设置…",
			Keywords: "audio mic speaker rnnoise 麦克风 扬声器",
			Shortcut: command.Shortcut{Mods: ui.Cmd, Key: ui.KeyComma},
		},
		command.Item{
			ID:       "action:toggle-mic",
			Title:    ternaryString(w.micMuted, "取消闭麦", "闭麦"),
			Keywords: "mute mic microphone 麦克风",
			Shortcut: command.Shortcut{Mods: ui.Cmd, Key: ui.KeyM},
		},
		command.Item{
			ID:       "action:toggle-speaker",
			Title:    ternaryString(w.speakerMuted, "取消静音", "静音"),
			Keywords: "deafen speaker output 扬声器",
			Shortcut: command.Shortcut{Mods: ui.Cmd | ui.Shift, Key: ui.KeyD},
		},
		command.Item{
			ID:       "action:toggle-sidebar",
			Title:    ternaryString(w.sidebarOpen, "隐藏侧边栏", "显示侧边栏"),
			Keywords: "sidebar navigation 侧边栏",
			Shortcut: command.Shortcut{Mods: ui.Cmd, Key: ui.KeyB},
		},
		command.Item{
			ID:       "action:toggle-inspector",
			Title:    ternaryString(w.inspectorOpen, "隐藏检查器", "显示检查器"),
			Keywords: "inspector details info 详情",
			Shortcut: command.Shortcut{Mods: ui.Cmd, Key: ui.KeyI},
		},
	)

	connecting := w.snapshot.Status == ts.StatusConnecting || w.snapshot.Reconnecting
	if (w.snapshot.HasLastConnect || w.currentBookmark() != nil) && !connecting {
		items = append(items, command.Item{
			ID:       "action:reconnect",
			Title:    "重新连接当前服务器",
			Keywords: "reconnect retry 重连",
		})
	}
	if connected || connecting {
		items = append(items, command.Item{
			ID:       "action:disconnect",
			Title:    "断开连接",
			Keywords: "disconnect leave 断开",
		})
	}

	for _, bm := range w.savedBookmarks {
		name := bookmarkDisplayName(bm)
		items = append(items, command.Item{
			ID:       "bookmark:" + bm.ID,
			Title:    "连接书签：" + name,
			Detail:   bm.Address,
			Keywords: "bookmark server " + bm.Address + " " + bm.Nickname,
		})
	}

	if connected {
		for _, ch := range w.snapshot.View.Channels() {
			detail := "加入频道"
			if ch.ID == w.snapshot.SelfChannelID {
				detail = "当前所在频道"
			}
			items = append(items, command.Item{
				ID:       fmt.Sprintf("channel:%d", ch.ID),
				Title:    "# " + ch.Name,
				Detail:   detail,
				Keywords: "channel join 频道 " + ch.Topic,
			})
		}
		for _, m := range w.snapshot.View.Clients() {
			if m.ID == w.snapshot.SelfID {
				continue
			}
			chName := ""
			if ch, ok := w.snapshot.View.Channel(m.ChannelID); ok {
				chName = ch.Name
			}
			items = append(items, command.Item{
				ID:       fmt.Sprintf("member:%d", m.ID),
				Title:    "@ " + m.Nickname,
				Detail:   ternaryString(chName != "", "私聊 · "+chName, "发起私聊"),
				Keywords: "member user pm chat 成员 私聊 " + chName,
			})
		}
	}

	return items
}

func (w *Window) runCommand(id string) {
	switch {
	case id == "action:connect":
		w.openConnectDialog(nil)
	case id == "action:audio":
		w.openAudioSettings()
	case id == "action:toggle-mic":
		w.micMuted = !w.micMuted
		w.setMicrophoneMuted(w.micMuted)
	case id == "action:toggle-speaker":
		w.speakerMuted = !w.speakerMuted
		w.setSpeakerMuted(w.speakerMuted)
	case id == "action:toggle-sidebar":
		w.sidebarOpen = !w.sidebarOpen
	case id == "action:toggle-inspector":
		w.toggleInspector()
	case id == "action:reconnect":
		if bm := w.currentBookmark(); bm != nil {
			w.connectBookmark(*bm)
		} else {
			w.reconnect()
		}
	case id == "action:disconnect":
		w.disconnect()
	case strings.HasPrefix(id, "bookmark:"):
		bmID := strings.TrimPrefix(id, "bookmark:")
		for _, bm := range w.savedBookmarks {
			if bm.ID == bmID {
				w.connectBookmark(bm)
				return
			}
		}
	case strings.HasPrefix(id, "channel:"):
		var cid uint64
		if _, err := fmt.Sscanf(id, "channel:%d", &cid); err == nil {
			if ch, ok := w.snapshot.View.Channel(ts.ChannelID(cid)); ok {
				w.requestJoinChannel(ch)
			}
		}
	case strings.HasPrefix(id, "member:"):
		var cid uint16
		if _, err := fmt.Sscanf(id, "member:%d", &cid); err == nil {
			if member, ok := w.snapshot.View.Client(ts.ClientID(cid)); ok {
				w.openPrivateChat(member)
			}
		}
	}
}

func (w *Window) applySnapshot(snap teamspeak.ServerSnapshot) {
	if snap.SessionGen != w.lastSessionGen {
		w.lastSessionGen = snap.SessionGen
		w.lastViewRev = 0
		w.lastSelfChannel = 0
		w.lastSeenMsgID = 0
		w.privatePeerID = 0
		w.privatePeer = ""
		w.unreadPrivate = 0
		if w.chatTab == 2 {
			w.chatTab = 0
		}
		w.selectedTreeRow = -1
		clear(w.seenChannels)
		w.treeState.Generation++
		w.passwordPrompt.open = false

		w.inspector.kind = detailTargetServer
		w.inspector.sessionGen = snap.SessionGen
		w.inspector.channelID = 0
		w.inspector.clientID = 0
		w.inspector.loadingChannel = 0
		w.inspector.loadError = ""
		clear(w.inspector.channelCache)
		w.appAudio.opGen++
		w.appAudio.busy = false
		w.appAudio.activeID = ""
		w.appAudio.activeName = ""
	}

	w.snapshot = snap
	w.micMuted = snap.MicrophoneMuted
	w.speakerMuted = snap.SpeakerMuted
	if snap.Status == ts.StatusDisconnected && !snap.Reconnecting {
		if w.appAudio.activeID != "" || w.appAudio.busy {
			w.appAudio.opGen++
			w.appAudio.busy = false
		}
		w.appAudio.activeID = ""
		w.appAudio.activeName = ""
	}

	if snap.View.Revision != w.lastViewRev || snap.SelfChannelID != w.lastSelfChannel {
		w.lastViewRev = snap.View.Revision
		w.lastSelfChannel = snap.SelfChannelID
		w.treeState.Generation++

		channels := snap.View.Channels()
		present := make(map[ts.ChannelID]bool, len(channels))
		for _, ch := range channels {
			present[ch.ID] = true
			if !w.seenChannels[ch.ID] {
				w.seenChannels[ch.ID] = true
				w.treeState.Open.Add(treeNodeKey{kind: treeNodeChannel, channelID: ch.ID})
			}
		}
		for id := range w.seenChannels {
			if !present[id] {
				delete(w.seenChannels, id)
			}
		}
	}

	// Track incoming private messages by monotonic message ID.
	for _, msg := range snap.Messages {
		if msg.ID <= w.lastSeenMsgID {
			continue
		}
		w.lastSeenMsgID = msg.ID
		if msg.Target == ts.TextMessageTargetClient && msg.PeerID != 0 {
			if w.privatePeerID == 0 {
				w.privatePeerID = msg.PeerID
				w.privatePeer = msg.PeerName
			} else if w.privatePeerID == msg.PeerID && msg.PeerName != "" {
				w.privatePeer = msg.PeerName
			}
			if w.chatTab != 2 && msg.SenderID != snap.SelfID {
				w.unreadPrivate++
			}
		}
	}
}

func (w *Window) notifyError(prefix string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, teamspeak.ErrStaleSession) {
		return
	}
	w.dispatch(func() {
		w.pendingToasts = append(w.pendingToasts, pendingToast{
			title: fmt.Sprintf("%s：%v", prefix, err),
			kind:  "error",
		})
	})
}

func (w *Window) connectWithParams(params teamspeak.ConnectParams) {
	ctx := w.ctx
	go func() {
		if err := w.service.Connect(ctx, params); err != nil {
			w.notifyError("连接失败", err)
		}
	}()
}

func (w *Window) reconnect() {
	ctx := w.ctx
	go func() {
		if err := w.service.Reconnect(ctx); err != nil {
			w.notifyError("连接失败", err)
		}
	}()
}

func (w *Window) connectBookmark(b storage.Bookmark) {
	w.connectWithParams(teamspeak.ConnectParams{
		BookmarkID:     b.ID,
		Address:        b.Address,
		Nickname:       b.Nickname,
		ServerPassword: b.ServerPassword,
		DefaultChannel: b.DefaultChannel,
	})
}

func (w *Window) disconnect() {
	ctx := w.ctx
	go func() {
		if err := w.service.Disconnect(ctx); err != nil {
			w.notifyError("断开失败", err)
		}
	}()
}

func (w *Window) requestJoinChannel(ch ts.Channel) {
	if ch.ID == w.snapshot.SelfChannelID {
		return
	}
	if ch.HasPassword {
		w.passwordPrompt = passwordPromptState{
			open:        true,
			sessionGen:  w.snapshot.SessionGen,
			channelID:   ch.ID,
			channelName: ch.Name,
		}
		return
	}
	w.joinChannel(w.snapshot.SessionGen, ch.ID, "")
}

func (w *Window) joinChannel(sessionGen uint64, channelID ts.ChannelID, password string) {
	ctx := w.ctx
	go func() {
		if err := w.service.MoveToChannel(ctx, sessionGen, channelID, password); err != nil {
			w.notifyError("切换频道失败", err)
		}
	}()
}

func (w *Window) setMicrophoneMuted(muted bool) {
	ctx := w.ctx
	go func() {
		if err := w.service.SetMicrophoneMuted(ctx, muted); err != nil {
			w.notifyError("切换闭麦失败", err)
		}
	}()
}

func (w *Window) setSpeakerMuted(muted bool) {
	ctx := w.ctx
	go func() {
		if err := w.service.SetSpeakerMuted(ctx, muted); err != nil {
			w.notifyError("切换静音失败", err)
		}
	}()
}

func (w *Window) sendCurrentMessage() {
	body := strings.TrimSpace(w.composerText)
	if body == "" {
		return
	}

	target, peerID, ok := w.activeChatTarget()
	if !ok {
		return
	}
	sessionGen := w.snapshot.SessionGen
	sentDraft := w.composerText
	w.composerText = ""

	ctx := w.ctx
	go func() {
		if err := w.service.SendMessage(ctx, sessionGen, target, peerID, body); err != nil {
			w.dispatch(func() {
				if w.snapshot.SessionGen == sessionGen && w.composerText == "" {
					w.composerText = sentDraft
				}
			})
			w.notifyError("发送失败", err)
		}
	}()
}

func (w *Window) activeChatTarget() (ts.TextMessageTarget, ts.ClientID, bool) {
	switch w.chatTab {
	case 1:
		return ts.TextMessageTargetServer, 0, true
	case 2:
		if w.privatePeerID == 0 {
			return ts.TextMessageTargetClient, 0, false
		}
		return ts.TextMessageTargetClient, w.privatePeerID, true
	default:
		return ts.TextMessageTargetChannel, 0, true
	}
}

func (w *Window) openPrivateChat(member ts.ClientEntry) {
	if member.ID == 0 || member.ID == w.snapshot.SelfID {
		return
	}
	w.privatePeerID = member.ID
	w.privatePeer = member.Nickname
	w.chatTab = 2
	w.unreadPrivate = 0
}

func (w *Window) openConnectDialog(existing *storage.Bookmark) {
	if existing != nil {
		w.connectForm = connectFormState{
			open:           true,
			editingID:      existing.ID,
			name:           existing.Name,
			address:        existing.Address,
			nickname:       existing.Nickname,
			serverPassword: existing.ServerPassword,
			defaultChannel: existing.DefaultChannel,
			saveBookmark:   true,
			connectNow:     false,
		}
		return
	}

	defaultNick := w.snapshot.SelfNickname()
	if defaultNick == "" {
		defaultNick = "TeamSpeakUser"
	}
	w.connectForm = connectFormState{
		open:         true,
		nickname:     defaultNick,
		saveBookmark: true,
		connectNow:   true,
	}
}

func (w *Window) requestDeleteBookmark(bm storage.Bookmark) {
	w.deleteConfirm = deleteBookmarkState{
		open:         true,
		bookmarkID:   bm.ID,
		bookmarkName: bookmarkDisplayName(bm),
	}
}

func (w *Window) deleteBookmark(id string) {
	next := slices.DeleteFunc(slices.Clone(w.savedBookmarks), func(b storage.Bookmark) bool {
		return b.ID == id
	})
	w.saveBookmarks(next)
}

func (w *Window) toggleInspector() {
	if w.inspectorOpen {
		w.inspectorOpen = false
		return
	}
	w.syncInspectorWithSelection()
	w.inspectorOpen = true
}

func (w *Window) syncInspectorWithSelection() {
	if w.selectedTreeRow >= 0 && w.selectedTreeRow < w.treeState.Rows() {
		item := w.treeState.Item(w.selectedTreeRow)
		switch item.kind {
		case treeNodeChannel:
			w.inspectChannel(item.channelID)
			return
		case treeNodeMember:
			w.inspectMember(item.clientID)
			return
		}
	}
	w.inspectServer()
}

func (w *Window) inspectServer() {
	w.inspector.kind = detailTargetServer
	w.inspector.sessionGen = w.snapshot.SessionGen
	w.inspector.channelID = 0
	w.inspector.clientID = 0
	w.inspector.loadingChannel = 0
	w.inspector.loadError = ""
}

func (w *Window) inspectMember(clientID ts.ClientID) {
	w.inspector.kind = detailTargetMember
	w.inspector.sessionGen = w.snapshot.SessionGen
	w.inspector.clientID = clientID
	w.inspector.channelID = 0
	w.inspector.loadingChannel = 0
	w.inspector.loadError = ""
}

func (w *Window) inspectChannel(channelID ts.ChannelID) {
	gen := w.snapshot.SessionGen
	w.inspector.kind = detailTargetChannel
	w.inspector.sessionGen = gen
	w.inspector.channelID = channelID
	w.inspector.clientID = 0
	w.inspector.loadError = ""

	if _, cached := w.inspector.channelCache[channelID]; cached || w.snapshot.Status != ts.StatusConnected {
		w.inspector.loadingChannel = 0
		return
	}
	if w.inspector.loadingChannel == channelID {
		return
	}
	w.inspector.loadingChannel = channelID

	ctx := w.ctx
	go func() {
		info, err := w.service.ChannelDetails(ctx, gen, channelID)
		w.dispatch(func() {
			if w.snapshot.SessionGen != gen {
				return
			}
			if w.inspector.loadingChannel == channelID {
				w.inspector.loadingChannel = 0
			}
			if err != nil {
				if w.inspector.kind == detailTargetChannel && w.inspector.channelID == channelID {
					w.inspector.loadError = err.Error()
				}
				return
			}
			w.inspector.channelCache[channelID] = info
		})
	}()
}

func (w *Window) openServerInspector() {
	w.inspectServer()
	w.inspectorOpen = true
}

func (w *Window) openChannelInspector(channelID ts.ChannelID) {
	w.inspectChannel(channelID)
	w.inspectorOpen = true
}

func (w *Window) openMemberInspector(clientID ts.ClientID) {
	w.inspectMember(clientID)
	w.inspectorOpen = true
}

func (w *Window) openAudioSettings() {
	settings := storage.DefaultAudioSettings()
	if w.audioService != nil {
		settings = w.audioService.Settings()
	}

	inOpts, inLabels, selectedIn := buildDeviceOptions(nil, settings.InputDeviceID)
	outOpts, outLabels, selectedOut := buildDeviceOptions(nil, settings.OutputDeviceID)

	w.audioModal.loadGen++
	gen := w.audioModal.loadGen
	w.audioModal = audioSettingsModalState{
		open:                true,
		loadGen:             gen,
		inputOptions:        inOpts,
		outputOptions:       outOpts,
		inputLabels:         inLabels,
		outputLabels:        outLabels,
		selectedInputLabel:  selectedIn,
		selectedOutputLabel: selectedOut,
		noiseSuppression:    settings.NoiseSuppression,
		echoCancellation:    settings.EchoCancellation,
		autoLeveling:        settings.AutoLeveling,
	}

	if w.audioService == nil {
		return
	}
	svc := w.audioService
	go func() {
		inputs, inErr := svc.InputDevices()
		outputs, outErr := svc.OutputDevices()
		stats, statsErr := svc.Stats()
		cur := svc.Settings()

		w.dispatch(func() {
			if !w.audioModal.open || w.audioModal.loadGen != gen {
				return
			}
			if inErr == nil {
				w.audioModal.inputOptions, w.audioModal.inputLabels, w.audioModal.selectedInputLabel =
					buildDeviceOptions(inputs, cur.InputDeviceID)
			} else {
				w.notifyError("枚举输入设备失败", inErr)
			}
			if outErr == nil {
				w.audioModal.outputOptions, w.audioModal.outputLabels, w.audioModal.selectedOutputLabel =
					buildDeviceOptions(outputs, cur.OutputDeviceID)
			} else {
				w.notifyError("枚举输出设备失败", outErr)
			}
			if statsErr == nil {
				w.audioModal.stats = stats
				w.audioModal.hasStats = true
			}
		})
	}()
}

func (w *Window) refreshAudioStats() {
	if w.audioService == nil {
		return
	}
	gen := w.audioModal.loadGen
	svc := w.audioService
	go func() {
		st, err := svc.Stats()
		if err != nil {
			w.notifyError("读取音频诊断失败", err)
			return
		}
		w.dispatch(func() {
			if !w.audioModal.open || w.audioModal.loadGen != gen {
				return
			}
			w.audioModal.stats = st
			w.audioModal.hasStats = true
		})
	}()
}

func (w *Window) applyAudioModalSettings() {
	next := storage.AudioSettings{
		InputDeviceID:    resolveDeviceID(w.audioModal.inputOptions, w.audioModal.selectedInputLabel),
		OutputDeviceID:   resolveDeviceID(w.audioModal.outputOptions, w.audioModal.selectedOutputLabel),
		NoiseSuppression: w.audioModal.noiseSuppression,
		EchoCancellation: w.audioModal.echoCancellation,
		AutoLeveling:     w.audioModal.autoLeveling,
	}

	if w.audioService == nil {
		if w.audioStore != nil {
			if err := w.audioStore.Save(next); err != nil {
				w.notifyError("保存音频设置失败", err)
			}
		}
		return
	}

	svc := w.audioService
	store := w.audioStore
	gen := w.audioModal.loadGen
	go func() {
		if err := svc.ApplySettings(next); err != nil {
			actual := svc.Settings()
			w.dispatch(func() {
				if w.audioModal.open && w.audioModal.loadGen == gen {
					w.audioModal.noiseSuppression = actual.NoiseSuppression
					w.audioModal.echoCancellation = actual.EchoCancellation
					w.audioModal.autoLeveling = actual.AutoLeveling
					w.audioModal.selectedInputLabel = labelForDeviceID(w.audioModal.inputOptions, actual.InputDeviceID)
					w.audioModal.selectedOutputLabel = labelForDeviceID(w.audioModal.outputOptions, actual.OutputDeviceID)
				}
			})
			w.notifyError("应用音频设置失败", err)
			return
		}
		if store != nil {
			if err := store.Save(next); err != nil {
				w.notifyError("保存音频设置失败", err)
			}
		}
	}()
}

func (w *Window) toggleAppAudioPopover() {
	if w.appAudio.open {
		w.appAudio.open = false
		return
	}
	w.appAudio.open = true
	if w.audioService != nil && !w.appAudio.busy {
		activeID, _ := w.audioService.AppAudioState()
		w.appAudio.activeID = activeID
		w.appAudio.activeName = appDisplayName(w.appAudio.apps, activeID, w.appAudio.activeName)
	}
	w.refreshAppAudioList()
}

func (w *Window) refreshAppAudioList() {
	w.appAudio.loadGen++
	gen := w.appAudio.loadGen
	if w.audioService == nil {
		w.appAudio.loading = false
		w.appAudio.loadError = ""
		w.appAudio.apps = nil
		return
	}
	w.appAudio.loading = true
	w.appAudio.loadError = ""
	svc := w.audioService
	go func() {
		apps, err := svc.AudioApps()
		w.dispatch(func() {
			if w.appAudio.loadGen != gen {
				return
			}
			w.appAudio.loading = false
			if err != nil {
				w.appAudio.loadError = err.Error()
				w.notifyError("枚举音频应用失败", err)
				return
			}
			w.appAudio.loadError = ""
			w.appAudio.apps = apps
			w.appAudio.activeName = appDisplayName(apps, w.appAudio.activeID, w.appAudio.activeName)
		})
	}()
}

func (w *Window) selectAppAudio(app audioengine.AudioApp) {
	if app.ID == "" || w.appAudio.busy {
		return
	}
	if app.ID == w.appAudio.activeID {
		w.stopAppAudio()
		return
	}
	if w.snapshot.Status != ts.StatusConnected {
		w.notifyError("共享应用音频失败", errors.New("请先连接到语音频道"))
		return
	}
	if w.audioService == nil {
		w.notifyError("音频引擎未就绪", errors.New("audio engine unavailable"))
		return
	}

	w.appAudio.opGen++
	opGen := w.appAudio.opGen
	sessionGen := w.snapshot.SessionGen
	w.appAudio.busy = true
	svc := w.audioService
	go func() {
		err := svc.StartAppAudio(app.ID)
		actualID, _ := svc.AppAudioState()
		w.dispatch(func() {
			stale := w.snapshot.SessionGen != sessionGen || w.appAudio.opGen != opGen
			if w.appAudio.opGen == opGen {
				w.appAudio.busy = false
			}
			if stale {
				if err == nil && actualID == app.ID && w.snapshot.SessionGen != sessionGen {
					go func() { _ = svc.StopAppAudio() }()
				}
				return
			}
			if err != nil {
				w.appAudio.activeID = actualID
				w.appAudio.activeName = appDisplayName(w.appAudio.apps, actualID, w.appAudio.activeName)
				w.notifyError("共享应用音频失败", err)
				return
			}
			w.appAudio.activeID = app.ID
			w.appAudio.activeName = app.Name
		})
	}()
}

func (w *Window) stopAppAudio() {
	if w.appAudio.busy {
		return
	}
	if w.audioService == nil {
		w.appAudio.activeID = ""
		w.appAudio.activeName = ""
		return
	}

	w.appAudio.opGen++
	opGen := w.appAudio.opGen
	w.appAudio.busy = true
	svc := w.audioService
	go func() {
		err := svc.StopAppAudio()
		actualID, _ := svc.AppAudioState()
		w.dispatch(func() {
			if w.appAudio.opGen != opGen {
				return
			}
			w.appAudio.busy = false
			if err != nil {
				w.appAudio.activeID = actualID
				w.appAudio.activeName = appDisplayName(w.appAudio.apps, actualID, w.appAudio.activeName)
				w.notifyError("停止共享失败", err)
				return
			}
			w.appAudio.activeID = ""
			w.appAudio.activeName = ""
		})
	}()
}

func (w *Window) setAppAudioVolume(volume float64) {
	if math.IsNaN(volume) || math.IsInf(volume, 0) {
		return
	}
	volume = max(0.0, min(1.0, volume))
	w.appAudio.volume = volume
	if w.audioService == nil {
		return
	}
	w.appAudioVolTarget.Store(math.Float64bits(volume))
	if !w.appAudioVolFlushing.CompareAndSwap(false, true) {
		return
	}
	svc := w.audioService
	go func() {
		for {
			bits := w.appAudioVolTarget.Load()
			latest := math.Float64frombits(bits)
			if err := svc.SetAppAudioVolume(latest); err != nil {
				w.notifyError("调节应用音量失败", err)
			}
			w.appAudioVolFlushing.Store(false)
			if w.appAudioVolTarget.Load() == bits || !w.appAudioVolFlushing.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

func appDisplayName(apps []audioengine.AudioApp, id, fallback string) string {
	if id == "" {
		return ""
	}
	for _, app := range apps {
		if app.ID == id {
			return app.Name
		}
	}
	if fallback != "" {
		return fallback
	}
	return id
}

const defaultDeviceOptionLabel = "系统默认"

func buildDeviceOptions(devices []audioengine.Device, selectedID string) ([]deviceOption, []string, string) {
	opts := make([]deviceOption, 0, len(devices)+2)
	opts = append(opts, deviceOption{id: "", label: defaultDeviceOptionLabel})

	usedLabels := map[string]int{defaultDeviceOptionLabel: 1}
	selectedLabel := defaultDeviceOptionLabel
	foundSelected := selectedID == ""

	for _, dev := range devices {
		base := dev.Name
		if base == "" {
			base = dev.ID
		}
		if dev.IsDefault {
			base += " (默认)"
		}
		label := base
		if count := usedLabels[base]; count > 0 {
			label = fmt.Sprintf("%s #%d", base, count+1)
		}
		usedLabels[base]++

		opts = append(opts, deviceOption{id: dev.ID, label: label})
		if selectedID != "" && dev.ID == selectedID {
			selectedLabel = label
			foundSelected = true
		}
	}

	// Preserve an unavailable saved device ID instead of silently resetting to system default.
	if !foundSelected {
		label := selectedID + " (当前不可用)"
		opts = append(opts, deviceOption{id: selectedID, label: label})
		selectedLabel = label
	}

	labels := make([]string, len(opts))
	for i, opt := range opts {
		labels[i] = opt.label
	}
	return opts, labels, selectedLabel
}

func resolveDeviceID(opts []deviceOption, selectedLabel string) string {
	for _, opt := range opts {
		if opt.label == selectedLabel {
			return opt.id
		}
	}
	return ""
}

func labelForDeviceID(opts []deviceOption, id string) string {
	for _, opt := range opts {
		if opt.id == id {
			return opt.label
		}
	}
	return defaultDeviceOptionLabel
}

func (w *Window) saveBookmarks(next []storage.Bookmark) {
	w.savedBookmarks = next
	if w.bookmarks == nil {
		return
	}
	if err := w.bookmarks.Save(next); err != nil {
		w.notifyError("保存书签失败", err)
	}
}

func (w *Window) currentBookmark() *storage.Bookmark {
	if w.snapshot.BookmarkID == "" {
		return nil
	}
	for i := range w.savedBookmarks {
		if w.savedBookmarks[i].ID == w.snapshot.BookmarkID {
			return &w.savedBookmarks[i]
		}
	}
	return nil
}

func bookmarkDisplayName(bm storage.Bookmark) string {
	if bm.Name != "" {
		return bm.Name
	}
	return bm.Address
}

func statusDotColor(t *ui.Theme, status ts.Status, reconnecting bool) ui.Color {
	switch {
	case status == ts.StatusConnected:
		return t.Success
	case status == ts.StatusConnecting || reconnecting:
		return t.Warning
	default:
		return t.TextMuted.Alpha(0.45)
	}
}

func statusLabel(status ts.Status, reconnecting bool) string {
	switch {
	case status == ts.StatusConnected:
		return "已连接"
	case reconnecting:
		return "正在重连…"
	case status == ts.StatusConnecting:
		return "正在连接…"
	default:
		return "未连接"
	}
}

func ternaryString(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}
