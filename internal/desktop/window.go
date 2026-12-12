package desktop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

const (
	defaultSidebarWidth   float32 = 372
	minSidebarWidth       float32 = 310
	maxSidebarWidth       float32 = 480
	minMainWorkspaceWidth float32 = 400
	sidebarResizeStep     float32 = 10
	topBarHeight          float32 = 52
)

// Theme-adaptive semantic colors (TS6 slate-navy + Discord floating dock in dark mode, clean equivalents in light).
var (
	colorSidebarBg         = s.LightDark(s.Hex("#f2f4f8"), s.Hex("#141923"))
	colorContentBg         = s.LightDark(s.Hex("#ffffff"), s.Hex("#111622"))
	colorElevatedBg        = s.LightDark(s.Hex("#f6f8fc"), s.Hex("#1a2234"))
	colorElevatedHover     = s.LightDark(s.Hex("#edf1f8"), s.Hex("#212b40"))
	colorComposerBg        = s.LightDark(s.Hex("#f3f5f9"), s.Hex("#1a2234"))
	colorUserDockBg        = s.LightDark(s.Hex("#ffffff"), s.Hex("#1d2029"))
	colorUserDockBorder    = s.LightDark(s.Hex("#d8dde7"), s.Hex("#2c3140"))
	colorMutedPillBg       = s.LightDark(s.RGBA(220, 38, 38, 0.14), s.RGBA(218, 55, 60, 0.24))
	colorMutedIcon         = s.LightDark(s.Hex("#dc2626"), s.Hex("#f23f42"))
	colorOnlineGreen       = s.Hex("#23a55a")
	colorHairline          = s.LightDark(s.Hex("#e1e5ee"), s.Hex("#242e42"))
	colorActiveChannelFill = s.LightDark(s.Palette.Accent.Alpha(0.11), s.Palette.Accent.Alpha(0.18))
	colorRowSelectFill     = s.LightDark(s.Palette.Text.Alpha(0.06), s.Palette.Text.Alpha(0.08))
	colorRowHoverSoft      = s.LightDark(s.Palette.Text.Alpha(0.03), s.Palette.Text.Alpha(0.05))
	colorDangerSurface     = s.LightDark(s.Palette.Danger.Alpha(0.12), s.Palette.Danger.Alpha(0.16))
	colorWarningSurface    = s.LightDark(s.Palette.Warning.Alpha(0.12), s.Palette.Warning.Alpha(0.16))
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
	SetAway(ctx context.Context, away bool, message string) error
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

type connectFormState struct {
	open           *ui.Signal[bool]
	editingID      *ui.Signal[string]
	name           *ui.Signal[string]
	address        *ui.Signal[string]
	nickname       *ui.Signal[string]
	serverPassword *ui.Signal[string]
	defaultChannel *ui.Signal[string]
	saveBookmark   *ui.Signal[bool]
	connectNow     bool
}

type passwordPromptState struct {
	open        *ui.Signal[bool]
	sessionGen  uint64
	channelID   ts.ChannelID
	channelName *ui.Signal[string]
	password    *ui.Signal[string]
}

type deleteBookmarkState struct {
	open         *ui.Signal[bool]
	bookmarkID   string
	bookmarkName *ui.Signal[string]
}

type deviceOption struct {
	id    string
	label string
}

const (
	settingsTabVoice      = "voice"
	settingsTabAppearance = "appearance"
	settingsTabAbout      = "about"
)

type audioSettingsModalState struct {
	open             *ui.Signal[bool]
	activeTab        *ui.Signal[string]
	searchQuery      *ui.Signal[string]
	advancedOpen     *ui.Signal[bool]
	loadGen          uint64
	inputVolume      *ui.Signal[float64]
	outputVolume     *ui.Signal[float64]
	noiseSuppression *ui.Signal[bool]
	echoCancellation *ui.Signal[bool]
	autoLeveling     *ui.Signal[bool]
	stats            *ui.Signal[audioengine.Stats]
	hasStats         *ui.Signal[bool]
}

type appAudioPopoverState struct {
	open       *ui.Signal[bool]
	loading    *ui.Signal[bool]
	busy       *ui.Signal[bool]
	loadGen    uint64
	opGen      uint64
	loadError  *ui.Signal[string]
	apps       *ui.Signal[[]audioengine.AudioApp]
	activeID   *ui.Signal[string]
	activeName *ui.Signal[string]
	volume     *ui.Signal[float64]
}

type pendingToast struct {
	title string
	kind  string
}

// Window holds the desktop UI signals and builds the MyGo 1.0 retained native view.
type Window struct {
	service      Service
	bookmarks    *storage.BookmarkStore
	audioService AudioSettingsService
	audioStore   *storage.AudioSettingsStore
	rawDispatch  func(func())

	ctx    context.Context
	cancel context.CancelFunc
	closed atomic.Bool
	uiCtx  *ui.Context

	unsubscribe func()

	savedBookmarks *ui.Signal[[]storage.Bookmark]
	snapshot       *ui.Signal[teamspeak.ServerSnapshot]

	sidebarOpen       *ui.Signal[bool]
	sidebarWidth      *ui.Signal[float32]
	sidebarSearch     *ui.Signal[string]
	bookmarksExpanded *ui.Signal[bool]
	quickAddress      *ui.Signal[string]
	quickNickname     *ui.Signal[string]

	micPopoverOpen     *ui.Signal[bool]
	micDeviceMenuOpen  *ui.Signal[bool]
	spkPopoverOpen     *ui.Signal[bool]
	spkDeviceMenuOpen  *ui.Signal[bool]
	quickInputDevices  *ui.Signal[[]audioengine.Device]
	quickOutputDevices *ui.Signal[[]audioengine.Device]
	quickInputID       *ui.Signal[string]
	quickOutputID      *ui.Signal[string]
	quickAudioSettings *ui.Signal[storage.AudioSettings]
	themeMode          *ui.Signal[int]

	treeExpanded    *ui.Set[treeNodeKey]
	selectedTreeKey *ui.Signal[treeNodeKey]
	seenChannels    map[ts.ChannelID]bool
	lastSessionGen  uint64
	lastViewRev     uint64
	lastSelfChannel ts.ChannelID

	composerText *ui.Signal[string]

	micMuted     *ui.Signal[bool]
	speakerMuted *ui.Signal[bool]
	away         *ui.Signal[bool]
	awayMessage  *ui.Signal[string]

	afkPopoverOpen *ui.Signal[bool]
	afkEditingMsg  *ui.Signal[bool]
	afkDraftMsg    *ui.Signal[string]

	connectForm          connectFormState
	passwordPrompt       passwordPromptState
	deleteConfirm        deleteBookmarkState
	audioModal           audioSettingsModalState
	appAudio             appAudioPopoverState
	appAudioVolTarget    atomic.Uint64
	appAudioVolFlushing  atomic.Bool
	audioApplyMu         sync.Mutex
	audioApplyPending    storage.AudioSettings
	audioApplyPendingGen uint64
	audioApplyQueued     bool
	audioApplyRunning    bool
	audioSettingsGen     uint64

	pendingToasts []pendingToast
}

// NewWindow constructs the main desktop Window state and binds to service updates.
func NewWindow(service Service, bookmarks *storage.BookmarkStore, dispatch func(func())) *Window {
	if dispatch == nil {
		dispatch = func(fn func()) { fn() }
	}

	ctx, cancel := context.WithCancel(context.Background())

	w := &Window{
		service:            service,
		bookmarks:          bookmarks,
		rawDispatch:        dispatch,
		ctx:                ctx,
		cancel:             cancel,
		savedBookmarks:     ui.NewSignalFunc([]storage.Bookmark(nil), nil),
		snapshot:           ui.NewSignalFunc(teamspeak.ServerSnapshot{}, nil),
		sidebarOpen:        ui.NewSignal(true),
		sidebarWidth:       ui.NewSignal(defaultSidebarWidth),
		sidebarSearch:      ui.NewSignal(""),
		bookmarksExpanded:  ui.NewSignal(true),
		quickAddress:       ui.NewSignal(""),
		quickNickname:      ui.NewSignal("TeamSpeakUser"),
		micPopoverOpen:     ui.NewSignal(false),
		micDeviceMenuOpen:  ui.NewSignal(false),
		spkPopoverOpen:     ui.NewSignal(false),
		spkDeviceMenuOpen:  ui.NewSignal(false),
		quickInputDevices:  ui.NewSignalFunc([]audioengine.Device(nil), nil),
		quickOutputDevices: ui.NewSignalFunc([]audioengine.Device(nil), nil),
		quickInputID:       ui.NewSignal(""),
		quickOutputID:      ui.NewSignal(""),
		quickAudioSettings: ui.NewSignal(storage.DefaultAudioSettings()),
		themeMode:          ui.NewSignal(0),
		treeExpanded:       ui.NewSet[treeNodeKey](),
		selectedTreeKey:    ui.NewSignal(treeNodeKey{}),
		seenChannels:       make(map[ts.ChannelID]bool),
		composerText:       ui.NewSignal(""),
		micMuted:           ui.NewSignal(false),
		speakerMuted:       ui.NewSignal(false),
		away:               ui.NewSignal(false),
		awayMessage:        ui.NewSignal(""),
		afkPopoverOpen:     ui.NewSignal(false),
		afkEditingMsg:      ui.NewSignal(false),
		afkDraftMsg:        ui.NewSignal(""),
		connectForm: connectFormState{
			open:           ui.NewSignal(false),
			editingID:      ui.NewSignal(""),
			name:           ui.NewSignal(""),
			address:        ui.NewSignal(""),
			nickname:       ui.NewSignal(""),
			serverPassword: ui.NewSignal(""),
			defaultChannel: ui.NewSignal(""),
			saveBookmark:   ui.NewSignal(true),
		},
		passwordPrompt: passwordPromptState{
			open:        ui.NewSignal(false),
			channelName: ui.NewSignal(""),
			password:    ui.NewSignal(""),
		},
		deleteConfirm: deleteBookmarkState{
			open:         ui.NewSignal(false),
			bookmarkName: ui.NewSignal(""),
		},
		audioModal: audioSettingsModalState{
			open:             ui.NewSignal(false),
			activeTab:        ui.NewSignal(settingsTabVoice),
			searchQuery:      ui.NewSignal(""),
			advancedOpen:     ui.NewSignal(false),
			inputVolume:      ui.NewSignal(1.0),
			outputVolume:     ui.NewSignal(1.0),
			noiseSuppression: ui.NewSignal(true),
			echoCancellation: ui.NewSignal(true),
			autoLeveling:     ui.NewSignal(true),
			stats:            ui.NewSignal(audioengine.Stats{}),
			hasStats:         ui.NewSignal(false),
		},
		appAudio: appAudioPopoverState{
			open:       ui.NewSignal(false),
			loading:    ui.NewSignal(false),
			busy:       ui.NewSignal(false),
			loadError:  ui.NewSignal(""),
			apps:       ui.NewSignalFunc([]audioengine.AudioApp(nil), nil),
			activeID:   ui.NewSignal(""),
			activeName: ui.NewSignal(""),
			volume:     ui.NewSignal(0.5),
		},
	}

	if bookmarks != nil {
		loaded, err := bookmarks.Load()
		if err != nil {
			w.pendingToasts = append(w.pendingToasts, pendingToast{
				title: "读取书签失败：" + err.Error(),
				kind:  "error",
			})
		} else {
			w.savedBookmarks.Set(loaded)
			if len(loaded) > 0 && strings.TrimSpace(loaded[0].Nickname) != "" {
				w.quickNickname.Set(strings.TrimSpace(loaded[0].Nickname))
			}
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
	cur := normalizeAudioSettings(audio.Settings())
	w.syncQuickAudioSignals(cur)
	activeID, vol := audio.AppAudioState()
	w.appAudio.activeID.Set(activeID)
	w.appAudio.volume.Set(vol)
	w.appAudio.activeName.Set(appDisplayName(w.appAudio.apps.Peek(), activeID, w.appAudio.activeName.Peek()))
	audio.SetAppAudioCallback(func(nextID string) {
		w.dispatch(func() {
			if w.appAudio.busy.Peek() {
				return
			}
			w.appAudio.activeID.Set(nextID)
			if nextID == "" {
				w.appAudio.activeName.Set("")
			} else {
				w.appAudio.activeName.Set(appDisplayName(w.appAudio.apps.Peek(), nextID, w.appAudio.activeName.Peek()))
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

func (w *Window) notifyError(prefix string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, teamspeak.ErrStaleSession) {
		return
	}
	title := prefix
	if err.Error() != "" {
		title += "：" + err.Error()
	}
	w.dispatch(func() {
		if w.uiCtx != nil {
			w.uiCtx.AddToast(ui.Toast{Title: title, Type: "error"})
			return
		}
		w.pendingToasts = append(w.pendingToasts, pendingToast{title: title, kind: "error"})
	})
}

// View builds the native desktop interface once for MyGo 1.0.
func (w *Window) View() {
	c := ui.Current()
	w.uiCtx = c
	c.SetMenuPresentation(ui.PopoverMenus)
	w.flushToasts(c)

	rootRow := ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(colorContentBg))
	rootSize := rootRow.Size()
	clampSidebarWidth := func(target, total float32) float32 {
		hi := maxSidebarWidth
		if total > 0 {
			if room := total - minMainWorkspaceWidth - 1; room < hi {
				hi = max(minSidebarWidth, room)
			}
		}
		return max(minSidebarWidth, min(hi, target))
	}
	effectiveSidebarWidth := func() float32 {
		return clampSidebarWidth(w.sidebarWidth.Get(), rootSize.Get().Width)
	}
	effectiveSidebarWidthPeek := func() float32 {
		return clampSidebarWidth(w.sidebarWidth.Peek(), rootSize.Peek().Width)
	}

	rootRow.Children(func() {
		ui.Show(w.sidebarOpen, func() {
			ui.Box().Style(
				s.Width(effectiveSidebarWidth),
				s.MinWidth(minSidebarWidth),
				s.MaxWidth(maxSidebarWidth),
				s.Shrink(1),
				s.Height(s.Fill),
				s.Overflow(s.Clip),
			).Children(func() {
				w.renderSidebar()
			})

			w.renderSidebarResizer(rootSize, clampSidebarWidth, effectiveSidebarWidth, effectiveSidebarWidthPeek)
		})

		// Keep the main workspace permanently mounted so toggling the sidebar preserves
		// composer focus and message list scroll state while enforcing minimum width.
		ui.Box().Style(
			s.Grow(1),
			s.MinWidth(minMainWorkspaceWidth),
			s.Height(s.Fill),
		).Children(func() {
			w.renderMainWorkspace()
		})
	})

	w.renderConnectModal()
	w.renderChannelPasswordModal()
	w.renderAudioSettingsModal()
	w.renderDeleteBookmarkAlert()
	w.renderToastViewport()
}

func (w *Window) renderSidebarResizer(
	rootSize ui.Reader[ui.Size],
	clampWidth func(target, total float32) float32,
	effectiveWidth func() float32,
	effectiveWidthPeek func() float32,
) {
	hovered := ui.NewSignal(false)
	dragging := ui.NewSignal(false)
	var dragStartWidth, dragStartX float32

	handle := ui.Box().
		Focusable().
		Role(ui.RoleSplitter).
		Label("调整侧边栏宽度").
		Step(float64(sidebarResizeStep)).
		OnKey(func(ev ui.KeyEvent) bool {
			if ev.Mods != 0 {
				return false
			}
			total := rootSize.Peek().Width
			switch ev.Key {
			case ui.KeyLeft:
				w.sidebarWidth.Set(clampWidth(effectiveWidthPeek()-sidebarResizeStep, total))
				return true
			case ui.KeyRight:
				w.sidebarWidth.Set(clampWidth(effectiveWidthPeek()+sidebarResizeStep, total))
				return true
			case ui.KeyHome:
				w.sidebarWidth.Set(clampWidth(minSidebarWidth, total))
				return true
			case ui.KeyEnd:
				w.sidebarWidth.Set(clampWidth(maxSidebarWidth, total))
				return true
			default:
				return false
			}
		}).
		Style(
			s.Width(1),
			s.Height(s.Fill),
			s.NoShrink(true),
			s.Background(func() s.Color {
				if hovered.Get() || dragging.Get() {
					return s.Palette.Accent
				}
				return colorHairline
			}),
		)

	ui.Effect(func() {
		hi := clampWidth(maxSidebarWidth, rootSize.Get().Width)
		handle.Range(float64(minSidebarWidth), float64(hi), float64(effectiveWidth()))
	})

	handle.Children(func() {
		grip := ui.Box().Style(
			s.Position(s.Absolute),
			s.Top(0),
			s.Bottom(0),
			s.Left(-3),
			s.Width(7),
			s.Cursor(s.CursorResizeEW),
		)
		grip.OnHover(func(in bool) { hovered.Set(in) })
		grip.OnPointer(func(ev ui.PointerEvent) {
			switch ev.Kind {
			case ui.PointerPress:
				if ev.Button != 0 {
					return
				}
				if ev.Clicks == 2 {
					w.sidebarWidth.Set(clampWidth(defaultSidebarWidth, rootSize.Peek().Width))
					return
				}
				dragStartWidth = effectiveWidthPeek()
				dragStartX = ev.Window.X
				dragging.Set(true)
			case ui.PointerMove:
				if !dragging.Peek() {
					return
				}
				w.sidebarWidth.Set(clampWidth(dragStartWidth+(ev.Window.X-dragStartX), rootSize.Peek().Width))
			case ui.PointerRelease, ui.PointerCancel:
				dragging.Set(false)
			}
		})
	})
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

func (w *Window) renderToastViewport() {
	ui.ToastViewport(func(viewport ui.Element) {
		viewport.Style(
			s.Position(s.Absolute),
			s.Bottom(16),
			s.Right(16),
			s.Align(s.End),
			s.Gap(8),
		)
	})
}

func (w *Window) applySnapshot(snap teamspeak.ServerSnapshot) {
	if snap.SessionGen != w.lastSessionGen {
		w.lastSessionGen = snap.SessionGen
		w.lastViewRev = 0
		w.lastSelfChannel = 0
		w.selectedTreeKey.Set(treeNodeKey{})
		clear(w.seenChannels)
		w.treeExpanded.Clear()
		w.passwordPrompt.open.Set(false)

		w.appAudio.opGen++
		w.appAudio.busy.Set(false)
		w.appAudio.activeID.Set("")
		w.appAudio.activeName.Set("")
	}

	w.snapshot.Set(snap)
	w.micMuted.Set(snap.MicrophoneMuted)
	w.speakerMuted.Set(snap.SpeakerMuted)
	w.away.Set(snap.Away)
	w.awayMessage.Set(snap.AwayMessage)
	if nick := strings.TrimSpace(snap.SelfNickname()); nick != "" {
		w.quickNickname.Set(nick)
	}
	if snap.Status == ts.StatusDisconnected && !snap.Reconnecting {
		if w.appAudio.activeID.Peek() != "" || w.appAudio.busy.Peek() {
			w.appAudio.opGen++
			w.appAudio.busy.Set(false)
		}
		w.appAudio.activeID.Set("")
		w.appAudio.activeName.Set("")
	}

	if snap.View.Revision != w.lastViewRev || snap.SelfChannelID != w.lastSelfChannel {
		w.lastViewRev = snap.View.Revision
		w.lastSelfChannel = snap.SelfChannelID

		channels := snap.View.Channels()
		present := make(map[ts.ChannelID]bool, len(channels))
		for _, ch := range channels {
			present[ch.ID] = true
			if !w.seenChannels[ch.ID] {
				w.seenChannels[ch.ID] = true
				w.treeExpanded.Add(treeNodeKey{kind: treeNodeChannel, channelID: ch.ID})
			}
		}
		for id := range w.seenChannels {
			if !present[id] {
				delete(w.seenChannels, id)
				w.treeExpanded.Delete(treeNodeKey{kind: treeNodeChannel, channelID: id})
			}
		}
	}
}

func (w *Window) connectWithParams(params teamspeak.ConnectParams) {
	ctx := w.ctx
	go func() {
		if err := w.service.Connect(ctx, params); err != nil {
			w.notifyError("连接失败", err)
		}
	}()
}

func (w *Window) connectBookmark(bm storage.Bookmark) {
	w.connectWithParams(teamspeak.ConnectParams{
		BookmarkID:     bm.ID,
		Address:        bm.Address,
		Nickname:       bm.Nickname,
		ServerPassword: bm.ServerPassword,
		DefaultChannel: bm.DefaultChannel,
	})
}

func (w *Window) reconnect() {
	ctx := w.ctx
	go func() {
		if err := w.service.Reconnect(ctx); err != nil {
			w.notifyError("重连失败", err)
		}
	}()
}

func (w *Window) disconnect() {
	ctx := w.ctx
	go func() {
		if err := w.service.Disconnect(ctx); err != nil {
			w.notifyError("断开连接失败", err)
		}
	}()
}

func (w *Window) requestJoinChannel(ch ts.Channel) {
	snap := w.snapshot.Peek()
	if snap.Status != ts.StatusConnected {
		return
	}
	if ch.ID == snap.SelfChannelID {
		return
	}
	if ch.HasPassword {
		w.passwordPrompt.sessionGen = snap.SessionGen
		w.passwordPrompt.channelID = ch.ID
		w.passwordPrompt.channelName.Set(ch.Name)
		w.passwordPrompt.password.Set("")
		w.passwordPrompt.open.Set(true)
		return
	}
	w.joinChannel(snap.SessionGen, ch.ID, "")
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

func (w *Window) setAway(away bool, message string) {
	msg := strings.TrimSpace(message)
	if !away {
		msg = ""
	}
	w.away.Set(away)
	w.awayMessage.Set(msg)
	ctx := w.ctx
	go func() {
		if err := w.service.SetAway(ctx, away, msg); err != nil {
			w.notifyError("切换离开状态失败", err)
		}
	}()
}

func (w *Window) toggleAFKPopover() {
	if w.afkPopoverOpen.Peek() {
		w.afkPopoverOpen.Set(false)
		w.afkEditingMsg.Set(false)
		return
	}
	w.closeQuickAudioPopovers()
	w.appAudio.open.Set(false)
	w.afkEditingMsg.Set(false)
	w.afkDraftMsg.Set(w.awayMessage.Peek())
	w.afkPopoverOpen.Set(true)
}

func (w *Window) openAFKMessageEditor() {
	w.afkDraftMsg.Set(w.awayMessage.Peek())
	w.afkEditingMsg.Set(true)
}

func (w *Window) submitAFKMessage() {
	msg := strings.TrimSpace(w.afkDraftMsg.Peek())
	w.afkEditingMsg.Set(false)
	w.afkPopoverOpen.Set(false)
	w.setAway(true, msg)
}

func (w *Window) sendCurrentMessage() {
	draft := w.composerText.Peek()
	body := strings.TrimSpace(draft)
	if body == "" {
		return
	}

	snap := w.snapshot.Peek()
	if snap.Status != ts.StatusConnected {
		return
	}
	sessionGen := snap.SessionGen
	w.composerText.Set("")

	ctx := w.ctx
	go func() {
		if err := w.service.SendMessage(ctx, sessionGen, ts.TextMessageTargetChannel, 0, body); err != nil {
			w.dispatch(func() {
				if w.snapshot.Peek().SessionGen == sessionGen && w.composerText.Peek() == "" {
					w.composerText.Set(draft)
				}
			})
			w.notifyError("发送失败", err)
		}
	}()
}

func (w *Window) openConnectDialog(existing *storage.Bookmark) {
	if existing != nil {
		w.connectForm.editingID.Set(existing.ID)
		w.connectForm.name.Set(existing.Name)
		w.connectForm.address.Set(existing.Address)
		w.connectForm.nickname.Set(existing.Nickname)
		w.connectForm.serverPassword.Set(existing.ServerPassword)
		w.connectForm.defaultChannel.Set(existing.DefaultChannel)
		w.connectForm.saveBookmark.Set(true)
		w.connectForm.connectNow = false
		w.connectForm.open.Set(true)
		return
	}

	defaultNick := w.displayNicknamePeek()
	w.connectForm.editingID.Set("")
	w.connectForm.name.Set("")
	w.connectForm.address.Set("")
	w.connectForm.nickname.Set(defaultNick)
	w.connectForm.serverPassword.Set("")
	w.connectForm.defaultChannel.Set("")
	w.connectForm.saveBookmark.Set(true)
	w.connectForm.connectNow = true
	w.connectForm.open.Set(true)
}

func (w *Window) requestDeleteBookmark(bm storage.Bookmark) {
	w.deleteConfirm.bookmarkID = bm.ID
	w.deleteConfirm.bookmarkName.Set(bookmarkDisplayName(bm))
	w.deleteConfirm.open.Set(true)
}

func (w *Window) deleteBookmark(id string) {
	next := slices.DeleteFunc(slices.Clone(w.savedBookmarks.Peek()), func(b storage.Bookmark) bool {
		return b.ID == id
	})
	w.saveBookmarks(next)
}

func (w *Window) closeQuickAudioPopovers() {
	w.micPopoverOpen.Set(false)
	w.micDeviceMenuOpen.Set(false)
	w.spkPopoverOpen.Set(false)
	w.spkDeviceMenuOpen.Set(false)
}

func (w *Window) toggleMicPopover() {
	if w.micPopoverOpen.Peek() {
		w.micPopoverOpen.Set(false)
		w.micDeviceMenuOpen.Set(false)
		return
	}
	w.spkPopoverOpen.Set(false)
	w.spkDeviceMenuOpen.Set(false)
	w.micDeviceMenuOpen.Set(false)
	w.micPopoverOpen.Set(true)
	w.refreshQuickAudioDevices()
}

func (w *Window) toggleSpkPopover() {
	if w.spkPopoverOpen.Peek() {
		w.spkPopoverOpen.Set(false)
		w.spkDeviceMenuOpen.Set(false)
		return
	}
	w.micPopoverOpen.Set(false)
	w.micDeviceMenuOpen.Set(false)
	w.spkDeviceMenuOpen.Set(false)
	w.spkPopoverOpen.Set(true)
	w.refreshQuickAudioDevices()
}

func (w *Window) openAudioSettings() {
	w.closeQuickAudioPopovers()
	w.appAudio.open.Set(false)
	w.afkPopoverOpen.Set(false)
	w.afkEditingMsg.Set(false)

	// Read from the UI's latest pending/applied audio settings so an in-flight
	// ApplySettings call cannot flash stale values back into the modal.
	settings := normalizeAudioSettings(w.quickAudioSettings.Peek())

	w.audioModal.loadGen++
	gen := w.audioModal.loadGen
	w.audioModal.activeTab.Set(settingsTabVoice)
	w.audioModal.searchQuery.Set("")
	w.syncQuickAudioSignals(settings)
	w.audioModal.hasStats.Set(false)
	w.audioModal.open.Set(true)

	if w.audioService == nil {
		return
	}
	svc := w.audioService
	go func() {
		inputs, inErr := svc.InputDevices()
		outputs, outErr := svc.OutputDevices()
		stats, statsErr := svc.Stats()

		w.dispatch(func() {
			if inErr == nil {
				w.quickInputDevices.Set(inputs)
			}
			if outErr == nil {
				w.quickOutputDevices.Set(outputs)
			}
			if !w.audioModal.open.Peek() || w.audioModal.loadGen != gen {
				return
			}
			if inErr != nil {
				w.notifyError("枚举输入设备失败", inErr)
			}
			if outErr != nil {
				w.notifyError("枚举输出设备失败", outErr)
			}
			if statsErr == nil {
				w.audioModal.stats.Set(stats)
				w.audioModal.hasStats.Set(true)
			}
		})
	}()
}

func (w *Window) applyThemeMode(mode int) {
	w.themeMode.Set(mode)
	if w.uiCtx == nil {
		return
	}
	switch mode {
	case 1:
		w.uiCtx.SetTheme(ui.DarkTheme())
	case 2:
		w.uiCtx.SetTheme(ui.LightTheme())
	default:
		w.uiCtx.SetTheme(nil)
	}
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
			if !w.audioModal.open.Peek() || w.audioModal.loadGen != gen {
				return
			}
			w.audioModal.stats.Set(st)
			w.audioModal.hasStats.Set(true)
		})
	}()
}

func (w *Window) syncQuickAudioSignals(cur storage.AudioSettings) {
	w.quickAudioSettings.Set(cur)
	w.quickInputID.Set(cur.InputDeviceID)
	w.quickOutputID.Set(cur.OutputDeviceID)
	w.audioModal.inputVolume.Set(cur.InputVolume)
	w.audioModal.outputVolume.Set(cur.OutputVolume)
	w.audioModal.noiseSuppression.Set(cur.NoiseSuppression)
	w.audioModal.echoCancellation.Set(cur.EchoCancellation)
	w.audioModal.autoLeveling.Set(cur.AutoLeveling)
}

func (w *Window) applyAudioModalSettings() {
	next := normalizeAudioSettings(storage.AudioSettings{
		InputDeviceID:    w.quickInputID.Peek(),
		OutputDeviceID:   w.quickOutputID.Peek(),
		InputVolume:      w.audioModal.inputVolume.Peek(),
		OutputVolume:     w.audioModal.outputVolume.Peek(),
		NoiseSuppression: w.audioModal.noiseSuppression.Peek(),
		EchoCancellation: w.audioModal.echoCancellation.Peek(),
		AutoLeveling:     w.audioModal.autoLeveling.Peek(),
	})
	w.syncQuickAudioSignals(next)
	w.enqueueAudioSettingsApply(next)
}

func (w *Window) setInputVolume(volume float64) {
	vol := normalizeAudioVolume(volume)
	w.audioModal.inputVolume.Set(vol)
	next := normalizeAudioSettings(w.quickAudioSettings.Peek())
	next.InputVolume = vol
	w.quickAudioSettings.Set(next)
	w.enqueueAudioSettingsApply(next)
}

func (w *Window) setOutputVolume(volume float64) {
	vol := normalizeAudioVolume(volume)
	w.audioModal.outputVolume.Set(vol)
	next := normalizeAudioSettings(w.quickAudioSettings.Peek())
	next.OutputVolume = vol
	w.quickAudioSettings.Set(next)
	w.enqueueAudioSettingsApply(next)
}

func (w *Window) selectQuickInputDevice(id string) {
	next := normalizeAudioSettings(w.quickAudioSettings.Peek())
	next.InputDeviceID = id
	w.quickAudioSettings.Set(next)
	w.quickInputID.Set(id)
	w.micDeviceMenuOpen.Set(false)
	w.enqueueAudioSettingsApply(next)
}

func (w *Window) selectQuickOutputDevice(id string) {
	next := normalizeAudioSettings(w.quickAudioSettings.Peek())
	next.OutputDeviceID = id
	w.quickAudioSettings.Set(next)
	w.quickOutputID.Set(id)
	w.spkDeviceMenuOpen.Set(false)
	w.enqueueAudioSettingsApply(next)
}

func (w *Window) refreshQuickAudioDevices() {
	if w.audioService == nil {
		return
	}
	svc := w.audioService
	go func() {
		inputs, inErr := svc.InputDevices()
		outputs, outErr := svc.OutputDevices()
		w.dispatch(func() {
			if inErr == nil {
				w.quickInputDevices.Set(inputs)
			}
			if outErr == nil {
				w.quickOutputDevices.Set(outputs)
			}
		})
	}()
}

func (w *Window) enqueueAudioSettingsApply(next storage.AudioSettings) {
	w.audioSettingsGen++
	targetGen := w.audioSettingsGen

	if w.audioService == nil {
		if w.audioStore != nil {
			if err := w.audioStore.Save(next); err != nil {
				w.notifyError("保存音频设置失败", err)
			}
		}
		return
	}

	w.audioApplyMu.Lock()
	w.audioApplyPending = next
	w.audioApplyPendingGen = targetGen
	w.audioApplyQueued = true
	if w.audioApplyRunning {
		w.audioApplyMu.Unlock()
		return
	}
	w.audioApplyRunning = true
	w.audioApplyMu.Unlock()

	svc := w.audioService
	store := w.audioStore
	go func() {
		for {
			w.audioApplyMu.Lock()
			if !w.audioApplyQueued {
				w.audioApplyRunning = false
				w.audioApplyMu.Unlock()
				return
			}
			target := w.audioApplyPending
			gen := w.audioApplyPendingGen
			w.audioApplyQueued = false
			w.audioApplyMu.Unlock()

			if err := svc.ApplySettings(target); err != nil {
				actual := normalizeAudioSettings(svc.Settings())
				w.dispatch(func() {
					if w.audioSettingsGen == gen {
						w.syncQuickAudioSignals(actual)
					}
				})
				w.notifyError("应用音频设置失败", err)
				continue
			}

			if store != nil {
				if err := store.Save(target); err != nil {
					w.notifyError("保存音频设置失败", err)
				}
			}
		}
	}()
}

func normalizeAudioVolume(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 1.0
	}
	return max(0.0, min(2.0, v))
}

func normalizeAudioSettings(s storage.AudioSettings) storage.AudioSettings {
	s.InputVolume = normalizeAudioVolume(s.InputVolume)
	s.OutputVolume = normalizeAudioVolume(s.OutputVolume)
	return s
}

func defaultDeviceMenuLabel(devices []audioengine.Device) string {
	for _, d := range devices {
		if d.IsDefault && strings.TrimSpace(d.Name) != "" {
			return "默认 - " + d.Name
		}
	}
	return defaultDeviceOptionLabel
}

func activeDeviceDisplayName(devices []audioengine.Device, selectedID string) string {
	for _, opt := range deviceMenuItems(devices, selectedID) {
		if opt.id == selectedID {
			return opt.label
		}
	}
	return defaultDeviceMenuLabel(devices)
}

func (w *Window) activeInputDeviceName() string {
	return activeDeviceDisplayName(w.quickInputDevices.Get(), w.quickAudioSettings.Get().InputDeviceID)
}

func (w *Window) activeOutputDeviceName() string {
	return activeDeviceDisplayName(w.quickOutputDevices.Get(), w.quickAudioSettings.Get().OutputDeviceID)
}

func (w *Window) filteredBookmarks() []storage.Bookmark {
	all := w.savedBookmarks.Get()
	q := strings.ToLower(strings.TrimSpace(w.sidebarSearch.Get()))
	if q == "" {
		return all
	}
	out := make([]storage.Bookmark, 0, len(all))
	for _, bm := range all {
		if strings.Contains(strings.ToLower(bm.Name), q) ||
			strings.Contains(strings.ToLower(bm.Address), q) ||
			strings.Contains(strings.ToLower(bm.Nickname), q) {
			out = append(out, bm)
		}
	}
	return out
}

func (w *Window) submitSidebarSearch() {
	query := strings.TrimSpace(w.sidebarSearch.Peek())
	if query == "" {
		return
	}
	lower := strings.ToLower(query)
	all := w.savedBookmarks.Peek()
	var matches []storage.Bookmark
	for _, bm := range all {
		if strings.EqualFold(bm.Name, query) || strings.EqualFold(bm.Address, query) {
			w.connectBookmark(bm)
			return
		}
		if strings.Contains(strings.ToLower(bm.Name), lower) ||
			strings.Contains(strings.ToLower(bm.Address), lower) {
			matches = append(matches, bm)
		}
	}
	if len(matches) == 1 {
		w.connectBookmark(matches[0])
		return
	}
	if !strings.ContainsAny(query, " \t") && (strings.Contains(query, ".") || strings.Contains(query, ":") || strings.EqualFold(query, "localhost")) {
		w.connectWithParams(teamspeak.ConnectParams{
			Address:  query,
			Nickname: w.displayNicknamePeek(),
		})
	}
}

func (w *Window) submitQuickConnect() {
	addr := strings.TrimSpace(w.quickAddress.Peek())
	if addr == "" {
		return
	}
	nick := strings.TrimSpace(w.quickNickname.Peek())
	if nick == "" {
		nick = w.displayNicknamePeek()
	}
	w.connectWithParams(teamspeak.ConnectParams{
		Address:  addr,
		Nickname: nick,
	})
}

func (w *Window) displayNickname() string {
	if nick := strings.TrimSpace(w.snapshot.Get().SelfNickname()); nick != "" {
		return nick
	}
	if nick := strings.TrimSpace(w.quickNickname.Get()); nick != "" {
		return nick
	}
	if bms := w.savedBookmarks.Get(); len(bms) > 0 && strings.TrimSpace(bms[0].Nickname) != "" {
		return strings.TrimSpace(bms[0].Nickname)
	}
	return "TeamSpeakUser"
}

func (w *Window) displayNicknamePeek() string {
	return ui.Untrack(w.displayNickname)
}

func (w *Window) toggleAppAudioPopover() {
	if w.appAudio.open.Peek() {
		w.appAudio.open.Set(false)
		return
	}
	w.appAudio.open.Set(true)
	if w.audioService != nil && !w.appAudio.busy.Peek() {
		activeID, _ := w.audioService.AppAudioState()
		w.appAudio.activeID.Set(activeID)
		w.appAudio.activeName.Set(appDisplayName(w.appAudio.apps.Peek(), activeID, w.appAudio.activeName.Peek()))
	}
	w.refreshAppAudioList()
}

func (w *Window) refreshAppAudioList() {
	w.appAudio.loadGen++
	gen := w.appAudio.loadGen
	if w.audioService == nil {
		w.appAudio.loading.Set(false)
		w.appAudio.loadError.Set("")
		w.appAudio.apps.Set(nil)
		return
	}
	w.appAudio.loading.Set(true)
	w.appAudio.loadError.Set("")
	svc := w.audioService
	go func() {
		apps, err := svc.AudioApps()
		w.dispatch(func() {
			if w.appAudio.loadGen != gen {
				return
			}
			w.appAudio.loading.Set(false)
			if err != nil {
				w.appAudio.loadError.Set(err.Error())
				w.notifyError("枚举音频应用失败", err)
				return
			}
			w.appAudio.loadError.Set("")
			w.appAudio.apps.Set(apps)
			w.appAudio.activeName.Set(appDisplayName(apps, w.appAudio.activeID.Peek(), w.appAudio.activeName.Peek()))
		})
	}()
}

func (w *Window) selectAppAudio(app audioengine.AudioApp) {
	if app.ID == "" || w.appAudio.busy.Peek() {
		return
	}
	if app.ID == w.appAudio.activeID.Peek() {
		w.stopAppAudio()
		return
	}
	snap := w.snapshot.Peek()
	if snap.Status != ts.StatusConnected {
		w.notifyError("共享应用音频失败", errors.New("请先连接到语音频道"))
		return
	}
	if w.audioService == nil {
		w.notifyError("音频引擎未就绪", errors.New("audio engine unavailable"))
		return
	}

	w.appAudio.opGen++
	opGen := w.appAudio.opGen
	sessionGen := snap.SessionGen
	w.appAudio.busy.Set(true)
	svc := w.audioService
	go func() {
		err := svc.StartAppAudio(app.ID)
		actualID, _ := svc.AppAudioState()
		w.dispatch(func() {
			curGen := w.snapshot.Peek().SessionGen
			stale := curGen != sessionGen || w.appAudio.opGen != opGen
			if w.appAudio.opGen == opGen {
				w.appAudio.busy.Set(false)
			}
			if stale {
				if err == nil && actualID == app.ID && curGen != sessionGen {
					go func() { _ = svc.StopAppAudio() }()
				}
				return
			}
			if err != nil {
				w.appAudio.activeID.Set(actualID)
				w.appAudio.activeName.Set(appDisplayName(w.appAudio.apps.Peek(), actualID, w.appAudio.activeName.Peek()))
				w.notifyError("共享应用音频失败", err)
				return
			}
			w.appAudio.activeID.Set(app.ID)
			w.appAudio.activeName.Set(app.Name)
		})
	}()
}

func (w *Window) stopAppAudio() {
	if w.appAudio.busy.Peek() {
		return
	}
	if w.audioService == nil {
		w.appAudio.activeID.Set("")
		w.appAudio.activeName.Set("")
		return
	}

	w.appAudio.opGen++
	opGen := w.appAudio.opGen
	w.appAudio.busy.Set(true)
	svc := w.audioService
	go func() {
		err := svc.StopAppAudio()
		actualID, _ := svc.AppAudioState()
		w.dispatch(func() {
			if w.appAudio.opGen != opGen {
				return
			}
			w.appAudio.busy.Set(false)
			if err != nil {
				w.appAudio.activeID.Set(actualID)
				w.appAudio.activeName.Set(appDisplayName(w.appAudio.apps.Peek(), actualID, w.appAudio.activeName.Peek()))
				w.notifyError("停止共享失败", err)
				return
			}
			w.appAudio.activeID.Set("")
			w.appAudio.activeName.Set("")
		})
	}()
}

func (w *Window) setAppAudioVolume(volume float64) {
	if math.IsNaN(volume) || math.IsInf(volume, 0) {
		return
	}
	volume = max(0.0, min(1.0, volume))
	w.appAudio.volume.Set(volume)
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

func deviceMenuItems(devices []audioengine.Device, selectedID string) []deviceOption {
	defaultLabel := defaultDeviceMenuLabel(devices)
	items := make([]deviceOption, 0, len(devices)+2)
	items = append(items, deviceOption{
		id:    "",
		label: defaultLabel,
	})
	usedLabels := map[string]bool{defaultLabel: true}
	foundSelected := selectedID == ""
	for _, dev := range devices {
		base := strings.TrimSpace(dev.Name)
		if base == "" {
			base = dev.ID
		}
		label := base
		for suffix := 2; usedLabels[label]; suffix++ {
			label = fmt.Sprintf("%s #%d", base, suffix)
		}
		usedLabels[label] = true
		items = append(items, deviceOption{id: dev.ID, label: label})
		if selectedID != "" && dev.ID == selectedID {
			foundSelected = true
		}
	}
	if !foundSelected {
		items = append(items, deviceOption{
			id:    selectedID,
			label: selectedID + " (当前不可用)",
		})
	}
	return items
}

func (w *Window) saveBookmarks(next []storage.Bookmark) {
	w.savedBookmarks.Set(next)
	if w.bookmarks == nil {
		return
	}
	if err := w.bookmarks.Save(next); err != nil {
		w.notifyError("保存书签失败", err)
	}
}

func (w *Window) currentBookmark() *storage.Bookmark {
	return w.findBookmark(w.savedBookmarks.Peek(), w.snapshot.Peek().BookmarkID)
}

func (w *Window) findBookmark(bookmarks []storage.Bookmark, bookmarkID string) *storage.Bookmark {
	if bookmarkID == "" {
		return nil
	}
	for i := range bookmarks {
		if bookmarks[i].ID == bookmarkID {
			bm := bookmarks[i]
			return &bm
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

func statusDotColor(status ts.Status, reconnecting bool) s.Color {
	switch {
	case status == ts.StatusConnected:
		return s.Palette.Success
	case status == ts.StatusConnecting || reconnecting:
		return s.Palette.Warning
	default:
		return s.Palette.TextMuted.Alpha(0.45)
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
