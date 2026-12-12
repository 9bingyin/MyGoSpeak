package desktop

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/myteamspeak"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

const (
	AppName                       = "MyGoSpeak"
	defaultSidebarWidth   float32 = 372
	minSidebarWidth       float32 = 310
	maxSidebarWidth       float32 = 480
	minMainWorkspaceWidth float32 = 400
	sidebarResizeStep     float32 = 10
	TopBarHeight                  = 52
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
	DownloadArtwork(context.Context, uint64, teamspeak.Artwork) ([]byte, error)
	SendImage(context.Context, uint64, ts.ChannelID, *teamspeak.ImageUpload) error
	DownloadChannelImage(context.Context, uint64, ts.ChannelID, string) ([]byte, error)
	PublishProfile(context.Context, teamspeak.MemberTarget, myteamspeak.VoiceProfile) error
	UploadAvatar(context.Context, teamspeak.MemberTarget, []byte) error
	MemberConnection(context.Context, teamspeak.MemberTarget) (ts.ClientConnectionInfo, error)
	ActOnMember(context.Context, teamspeak.MemberTarget, teamspeak.MemberAction, string, time.Duration) error
	Snapshot() teamspeak.ServerSnapshot
	RoundTrip() (tsclient.RoundTripEstimate, bool)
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
	SetMemberGains(uint64, map[ts.ClientID]float64)
	InputDevices() ([]audioengine.Device, error)
	OutputDevices() ([]audioengine.Device, error)
	Settings() storage.AudioSettings
	ApplySettings(settings storage.AudioSettings) error
	MonitorMicrophone(context.Context, func(float64)) error
	SetDiagnostics(bool) error
	Stats() (audioengine.Stats, error)
	AudioApps() ([]audioengine.AudioApp, error)
	StartAppAudio(appID string) error
	StopAppAudio() error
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
	identityID     *ui.Signal[string]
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

type appAudioPopoverState struct {
	open       *ui.Signal[bool]
	loading    *ui.Signal[bool]
	busy       *ui.Signal[bool]
	loadGen    uint64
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
	video         videoState
	memberVolumes *ui.Signal[map[string]storage.MemberVolume]
	memberPrompt  *ui.Signal[*memberPrompt]
	service       Service
	store         *storage.ProfileStore
	profile       *ui.Signal[storage.Profile]
	account       accountState
	mediaCtx      context.Context
	cancelMedia   context.CancelFunc
	serverIcons   map[string]ui.ImageSource
	artwork       map[teamspeak.Artwork]*artworkLoad
	downloadSlots chan struct{}
	badges        *ui.Signal[map[string]myteamspeak.Badge]
	loadingBadges bool
	audioService  AudioSettingsService
	audioStore    *storage.AudioSettingsStore
	rawDispatch   func(func())

	ctx    context.Context
	cancel context.CancelFunc
	closed atomic.Bool
	uiCtx  *ui.Context

	unsubscribe func()
	snapshot    *ui.Signal[teamspeak.ServerSnapshot]
	serverView  *ui.Signal[tsclient.ServerView]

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
	themeMode          *ui.Signal[int]
	flushPreferences   func()

	treeExpanded    *ui.Set[treeNodeKey]
	selectedTreeKey *ui.Signal[treeNodeKey]
	seenChannels    map[ts.ChannelID]bool

	composerText *ui.Signal[string]
	draftImage   *ui.Signal[*draftImage]
	zoomImage    *ui.Signal[*chatImage]
	imageBusy    *ui.Signal[bool]
	cancelImage  context.CancelFunc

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
	settings             settingsState
	appAudio             appAudioPopoverState
	deviceListGen        uint64
	audioApplyMu         sync.Mutex
	audioApplyWG         sync.WaitGroup
	audioApplyPending    storage.AudioSettings
	audioApplyPendingGen uint64
	audioApplyQueued     bool
	audioApplyRunning    bool
	audioSettingsGen     uint64

	pendingToasts []pendingToast
}

// NewWindow constructs the main desktop Window state and binds to service updates.
func NewWindow(service Service, store *storage.ProfileStore, dispatch func(func())) *Window {
	if dispatch == nil {
		dispatch = func(fn func()) { fn() }
	}

	ctx, cancel := context.WithCancel(context.Background())

	defaults := storage.DefaultAudioSettings()
	w := &Window{
		service:            service,
		store:              store,
		profile:            ui.NewSignalFunc(storage.Profile{}, nil),
		account:            newAccountState(),
		serverIcons:        make(map[string]ui.ImageSource),
		artwork:            make(map[teamspeak.Artwork]*artworkLoad),
		downloadSlots:      make(chan struct{}, 3),
		rawDispatch:        dispatch,
		ctx:                ctx,
		cancel:             cancel,
		snapshot:           ui.NewSignalFunc(teamspeak.ServerSnapshot{}, nil),
		serverView:         ui.NewSignalFunc(tsclient.ServerView{}, nil),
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
		themeMode:          ui.NewSignal(0),
		treeExpanded:       ui.NewSet[treeNodeKey](),
		selectedTreeKey:    ui.NewSignal(treeNodeKey{}),
		seenChannels:       make(map[ts.ChannelID]bool),
		composerText:       ui.NewSignal(""),
		draftImage:         ui.NewSignal[*draftImage](nil),
		zoomImage:          ui.NewSignal[*chatImage](nil),
		imageBusy:          ui.NewSignal(false),
		memberVolumes:      ui.NewSignalFunc(map[string]storage.MemberVolume{}, maps.Equal[map[string]storage.MemberVolume]),
		memberPrompt:       ui.NewSignal[*memberPrompt](nil),
		micMuted:           ui.NewSignal(false),
		speakerMuted:       ui.NewSignal(false),
		away:               ui.NewSignal(false),
		awayMessage:        ui.NewSignal(""),
		afkPopoverOpen:     ui.NewSignal(false),
		afkEditingMsg:      ui.NewSignal(false),
		afkDraftMsg:        ui.NewSignal(""),
		connectForm: connectFormState{
			identityID:     ui.NewSignal(""),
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
		settings: settingsState{
			open:             ui.NewSignal(false),
			activeTab:        ui.NewSignal(settingsTabVoice),
			debugSection:     ui.NewSignal(debugMetrics),
			searchQuery:      ui.NewSignal(""),
			inputDB:          ui.NewSignal(gainDB(defaults.InputVolume)),
			outputDB:         ui.NewSignal(gainDB(defaults.OutputVolume)),
			noiseSuppression: ui.NewSignal(defaults.NoiseSuppression),
			micLeveling:      ui.NewSignal(defaults.MicLeveling),
			echoCancellation: ui.NewSignal(defaults.EchoCancellation),
			autoLeveling:     ui.NewSignal(defaults.AutoLeveling),
			targetLUFS:       ui.NewSignal(defaults.TargetLUFS),
		},
		appAudio: appAudioPopoverState{
			open:       ui.NewSignal(false),
			loading:    ui.NewSignal(false),
			busy:       ui.NewSignal(false),
			loadError:  ui.NewSignal(""),
			apps:       ui.NewSignalFunc([]audioengine.AudioApp(nil), nil),
			activeID:   ui.NewSignal(""),
			activeName: ui.NewSignal(""),
			volume:     ui.NewSignal(defaults.AppAudioVolume),
		},
	}

	w.video = newVideoState()
	w.mediaCtx, w.cancelMedia = context.WithCancel(ctx)
	if store != nil {
		w.loadPreferences()
		local, err := store.Load()
		if err != nil {
			w.pendingToasts = append(w.pendingToasts, pendingToast{title: "读取本地资料失败：" + err.Error(), kind: "error"})
		} else {
			w.showProfile(local, true)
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
	cur := audio.Settings().Normalized()
	w.syncQuickAudioSignals(cur)
	w.refreshAppAudioState()
	audio.SetAppAudioCallback(func(string) {
		w.dispatch(func() {
			if !w.appAudio.busy.Peek() {
				w.refreshAppAudioState()
			}
		})
	})
}

// Close cancels in-flight UI tasks, drops future updates, and unsubscribes from service updates.
func (w *Window) Close() {
	if w.flushPreferences != nil {
		w.flushPreferences()
	}
	w.stopLive()
	w.closed.Store(true)
	w.cancel()
	w.audioApplyWG.Wait()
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
	w.applyThemeMode(w.themeMode.Peek())
	if w.store != nil {
		w.watchPreferences()
	}
	w.flushToasts()

	rootRow := ui.Row().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(colorContentBg),
		s.When(func() bool { return w.zoomImage.Get() != nil }, s.Blur(2)),
	)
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
		ui.Show(func() bool { return w.sidebarOpen.Get() && !w.video.fullscreen.Get() }, func() {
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

	w.renderLiveDialogs()
	w.renderImageViewer()
	w.renderConnectModal()
	w.renderChannelPasswordModal()
	w.renderSettingsDialog()
	w.renderDeleteBookmarkAlert()
	w.renderMemberPrompt()
	w.watchMemberGains()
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

func (w *Window) flushToasts() {
	c := ui.Current()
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
	previous := w.snapshot.Peek()
	newSession := snap.SessionGen != previous.SessionGen
	newConnection := newSession || snap.ConnectionID != previous.ConnectionID
	if newConnection || snap.SelfChannelID != previous.SelfChannelID || snap.Status != ts.StatusConnected {
		w.stopLive()
		w.video.picker.Set(nil)
		w.clearImage()
		w.zoomImage.Set(nil)
	}
	if newConnection {
		w.memberPrompt.Set(nil)
		w.cancelMedia()
		w.mediaCtx, w.cancelMedia = context.WithCancel(w.ctx)
		clear(w.artwork)
	}
	if newSession {
		w.selectedTreeKey.Set(treeNodeKey{})
		clear(w.seenChannels)
		w.treeExpanded.Clear()
		w.passwordPrompt.open.Set(false)

		w.appAudio.activeID.Set("")
		w.appAudio.activeName.Set("")
	}

	if !newSession && w.uiCtx != nil {
		var lastID uint64
		if n := len(previous.Messages); n > 0 {
			lastID = previous.Messages[n-1].ID
		}
		start := len(snap.Messages)
		for start > 0 && snap.Messages[start-1].ID > lastID {
			start--
		}
		for _, msg := range snap.Messages[start:] {
			if msg.Poke {
				w.uiCtx.AddToast(ui.Toast{Title: msg.Body})
			}
		}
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
		w.appAudio.activeID.Set("")
		w.appAudio.activeName.Set("")
	}

	if newConnection || snap.View.Revision != previous.View.Revision || snap.View.Status != previous.View.Status || snap.SelfChannelID != previous.SelfChannelID {
		w.serverView.Set(snap.View)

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

func (w *Window) connectWithParams(params teamspeak.ConnectParams, identityID string) {
	if w.account.signingOut {
		return
	}
	if w.store != nil {
		id, ok := w.profile.Peek().Identity(identityID)
		if !ok {
			w.notifyError("连接失败", errors.New("请先在设置中选择或创建身份"))
			return
		}
		key, err := id.Parse()
		if err != nil {
			w.notifyError("读取身份失败", err)
			return
		}
		params.Identity = key
		if params.Nickname == "" {
			params.Nickname = id.Nickname
			if params.Nickname == "" {
				params.Nickname = "TeamSpeakUser"
			}
		}
	}
	ctx := w.ctx
	go func() {
		if err := w.service.Connect(ctx, params); err != nil {
			w.notifyError("连接失败", err)
		}
	}()
}

func (w *Window) connectBookmark(bm storage.Bookmark) {
	w.connectWithParams(teamspeak.ConnectParams{
		BookmarkID:      bm.ID,
		Address:         bm.Address,
		Nickname:        bm.Nickname,
		ServerPassword:  bm.ServerPassword,
		DefaultChannel:  bm.DefaultChannel,
		ChannelPassword: bm.ChannelPassword,
	}, bm.IdentityID)
}

func (w *Window) reconnect() {
	if w.account.signingOut {
		return
	}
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
	snap := w.snapshot.Peek()
	if snap.Status != ts.StatusConnected || w.imageBusy.Peek() {
		return
	}
	if image := w.draftImage.Peek(); image != nil {
		w.sendImage(snap, image)
		return
	}
	draft := w.composerText.Peek()
	body := strings.TrimSpace(draft)
	if body == "" {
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
		w.connectForm.identityID.Set(existing.IdentityID)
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

	w.connectForm.identityID.Set("")
	w.connectForm.editingID.Set("")
	w.connectForm.name.Set("")
	w.connectForm.address.Set("")
	w.connectForm.nickname.Set("")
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
	next := slices.DeleteFunc(slices.Clone(w.profile.Peek().Bookmarks), func(b storage.Bookmark) bool {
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

func (w *Window) openSettings() {
	w.settings.debugSection.Set(debugMetrics)
	w.showSettings(settingsTabVoice)
}

func (w *Window) openConnectionLogs() {
	w.settings.debugSection.Set(debugLogs)
	w.showSettings(settingsTabDebug)
}

func (w *Window) showSettings(tab string) {
	w.closeQuickAudioPopovers()
	w.appAudio.open.Set(false)
	w.afkPopoverOpen.Set(false)
	w.afkEditingMsg.Set(false)

	w.settings.activeTab.Set(tab)
	w.settings.searchQuery.Set("")
	w.settings.open.Set(true)
}

func (w *Window) loadPreferences() {
	prefs, err := w.store.LoadPreferences()
	if err != nil {
		w.pendingToasts = append(w.pendingToasts, pendingToast{title: "读取偏好设置失败：" + err.Error(), kind: "error"})
		return
	}
	w.video.settings.Set(prefs.Video.Normalize())
	if prefs.Theme == 1 || prefs.Theme == 2 {
		w.themeMode.Set(prefs.Theme)
	}
	if prefs.SidebarWidth > 0 {
		w.sidebarWidth.Set(max(minSidebarWidth, min(maxSidebarWidth, prefs.SidebarWidth)))
	}
	w.memberVolumes.Set(prefs.MemberVolumes)
	w.sidebarOpen.Set(!prefs.SidebarHidden)
	w.bookmarksExpanded.Set(!prefs.BookmarksCollapsed)
	// Apply manual mute before the first connection can start capturing audio.
	if prefs.MicrophoneMuted {
		_ = w.service.SetMicrophoneMuted(w.ctx, true)
	}
	if prefs.SpeakerMuted {
		_ = w.service.SetSpeakerMuted(w.ctx, true)
	}
}

func (w *Window) watchPreferences() {
	c := ui.Current()
	first := true
	ui.WatchFunc(func() storage.Preferences {
		return storage.Preferences{
			MemberVolumes:      w.memberVolumes.Get(),
			Video:              w.video.settings.Get(),
			Theme:              w.themeMode.Get(),
			SidebarWidth:       w.sidebarWidth.Get(),
			SidebarHidden:      !w.sidebarOpen.Get(),
			BookmarksCollapsed: !w.bookmarksExpanded.Get(),
			MicrophoneMuted:    w.micMuted.Get(),
			SpeakerMuted:       w.speakerMuted.Get(),
		}
	}, func(next, prev storage.Preferences) {
		if first {
			first = false
			return
		}
		save := func() {
			w.flushPreferences = nil
			w.notifyError("保存偏好设置失败", w.store.SavePreferences(next))
		}
		if next.SidebarWidth != prev.SidebarWidth || !maps.Equal(next.MemberVolumes, prev.MemberVolumes) {
			cancel := c.After(200*time.Millisecond, save)
			ui.OnCleanup(cancel)
			w.flushPreferences = save
			return
		}
		save()
	}, nil)
}

func (w *Window) applyThemeMode(mode int) {
	switch mode {
	case 1:
		w.uiCtx.SetTheme(ui.DarkTheme())
	case 2:
		w.uiCtx.SetTheme(ui.LightTheme())
	default:
		w.uiCtx.SetTheme(nil)
	}
}

func (w *Window) syncQuickAudioSignals(cur storage.AudioSettings) {
	w.quickInputID.Set(cur.InputDeviceID)
	w.quickOutputID.Set(cur.OutputDeviceID)
	w.settings.inputDB.Set(gainDB(cur.InputVolume))
	w.settings.outputDB.Set(gainDB(cur.OutputVolume))
	w.settings.noiseSuppression.Set(noiseLabel(cur.NoiseSuppression))
	w.settings.micLeveling.Set(cur.MicLeveling)
	w.settings.echoCancellation.Set(cur.EchoCancellation)
	w.settings.autoLeveling.Set(cur.AutoLeveling)
	w.settings.targetLUFS.Set(cur.TargetLUFS)
	w.appAudio.volume.Set(cur.AppAudioVolume)
}

func (w *Window) applyAudioSettings() {
	noise := w.settings.noiseSuppression.Peek()
	if noise == "关闭" {
		noise = storage.NoiseOff
	}
	next := storage.AudioSettings{
		InputDeviceID:    w.quickInputID.Peek(),
		OutputDeviceID:   w.quickOutputID.Peek(),
		InputVolume:      linearGain(w.settings.inputDB.Peek()),
		OutputVolume:     linearGain(w.settings.outputDB.Peek()),
		NoiseSuppression: noise,
		MicLeveling:      w.settings.micLeveling.Peek(),
		EchoCancellation: w.settings.echoCancellation.Peek(),
		AutoLeveling:     w.settings.autoLeveling.Peek(),
		TargetLUFS:       w.settings.targetLUFS.Peek(),
		AppAudioVolume:   w.appAudio.volume.Peek(),
	}.Normalized()
	w.syncQuickAudioSignals(next)
	w.enqueueAudioSettingsApply(next)
}

func (w *Window) selectQuickInputDevice(id string) {
	w.quickInputID.Set(id)
	w.micDeviceMenuOpen.Set(false)
	w.applyAudioSettings()
}

func (w *Window) selectQuickOutputDevice(id string) {
	w.quickOutputID.Set(id)
	w.spkDeviceMenuOpen.Set(false)
	w.applyAudioSettings()
}

func (w *Window) refreshQuickAudioDevices() {
	if w.audioService == nil {
		return
	}
	w.deviceListGen++
	gen := w.deviceListGen
	svc := w.audioService
	go func() {
		inputs, inErr := svc.InputDevices()
		outputs, outErr := svc.OutputDevices()
		w.dispatch(func() {
			if gen != w.deviceListGen {
				return
			}
			if inErr == nil {
				w.quickInputDevices.Set(inputs)
			} else {
				w.notifyError("枚举输入设备失败", inErr)
			}
			if outErr == nil {
				w.quickOutputDevices.Set(outputs)
			} else {
				w.notifyError("枚举输出设备失败", outErr)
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
	w.audioApplyWG.Go(func() {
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
				actual := svc.Settings().Normalized()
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
	})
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
	return activeDeviceDisplayName(w.quickInputDevices.Get(), w.quickInputID.Get())
}

func (w *Window) activeOutputDeviceName() string {
	return activeDeviceDisplayName(w.quickOutputDevices.Get(), w.quickOutputID.Get())
}

func (w *Window) filteredBookmarks() []storage.Bookmark {
	all := w.profile.Get().Bookmarks
	q := strings.ToLower(strings.TrimSpace(w.sidebarSearch.Get()))
	if q == "" {
		return all
	}
	out := make([]storage.Bookmark, 0, len(all))
	for _, bm := range all {
		if strings.Contains(strings.ToLower(bookmarkDisplayName(bm)), q) ||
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
	all := w.profile.Peek().Bookmarks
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
			Nickname: w.defaultNickname(),
		}, "")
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
	}, "")
}

func (w *Window) displayNickname() string {
	if nick := strings.TrimSpace(w.snapshot.Get().SelfNickname()); nick != "" {
		return nick
	}
	if nick := strings.TrimSpace(w.quickNickname.Get()); nick != "" {
		return nick
	}
	if bms := w.profile.Get().Bookmarks; len(bms) > 0 && strings.TrimSpace(bms[0].Nickname) != "" {
		return strings.TrimSpace(bms[0].Nickname)
	}
	return "TeamSpeakUser"
}

func (w *Window) displayNicknamePeek() string {
	return ui.Untrack(w.displayNickname)
}

func (w *Window) outgoingMuted() bool {
	return w.micMuted.Get() || w.away.Get()
}

func (w *Window) refreshAppAudioState() {
	if w.audioService == nil {
		return
	}
	id, _ := w.audioService.AppAudioState()
	w.appAudio.activeID.Set(id)
	w.appAudio.activeName.Set(appDisplayName(w.appAudio.apps.Peek(), id, w.appAudio.activeName.Peek()))
}

func (w *Window) toggleAppAudioPopover() {
	if w.appAudio.open.Peek() {
		w.appAudio.open.Set(false)
		return
	}
	w.appAudio.open.Set(true)
	if w.audioService != nil && !w.appAudio.busy.Peek() {
		w.refreshAppAudioState()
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

	w.appAudio.busy.Set(true)
	svc := w.audioService
	go func() {
		err := svc.StartAppAudio(app.ID)
		w.dispatch(func() {
			w.appAudio.busy.Set(false)
			cur := w.snapshot.Peek()
			if cur.SessionGen != snap.SessionGen || cur.Status != ts.StatusConnected {
				if err == nil {
					w.stopAppAudio()
				}
				return
			}
			w.refreshAppAudioState()
			if err != nil {
				w.notifyError("共享应用音频失败", err)
			}
		})
	}()
}

func (w *Window) stopAppAudio() {
	if w.appAudio.busy.Peek() || w.audioService == nil {
		return
	}
	w.appAudio.busy.Set(true)
	svc := w.audioService
	go func() {
		err := svc.StopAppAudio()
		w.dispatch(func() {
			w.appAudio.busy.Set(false)
			w.refreshAppAudioState()
			if err != nil {
				w.notifyError("停止共享失败", err)
			}
		})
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

func (w *Window) saveBookmarks(next []storage.Bookmark) bool {
	p := w.profile.Peek()
	p.Bookmarks = next
	return w.saveProfile(p)
}

func (w *Window) currentBookmark() *storage.Bookmark {
	return w.findBookmark(w.profile.Peek().Bookmarks, w.snapshot.Peek().BookmarkID)
}

func (w *Window) findBookmark(bookmarks []storage.Bookmark, bookmarkID string) *storage.Bookmark {
	if bookmarkID == "" {
		return nil
	}
	for i := range bookmarks {
		if bookmarks[i].ID == bookmarkID {
			return &bookmarks[i]
		}
	}
	return nil
}

func bookmarkDisplayName(bm storage.Bookmark) string {
	name := bm.Name
	if name == "" {
		name = bm.Address
	}
	if bm.Folder != "" {
		return bm.Folder + " / " + name
	}
	return name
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
