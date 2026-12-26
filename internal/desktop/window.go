package desktop

import (
	"context"
	"errors"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"
	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/errcode"
	"github.com/honeybbq/teamspeak-go/stream"

	"mygospeak/internal/audioengine"
	"mygospeak/internal/errutil"
	"mygospeak/internal/live"
	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/netproxy"
	"mygospeak/internal/storage"
	"mygospeak/internal/teamspeak"
	"mygospeak/locales"
)

const (
	AppName                       = "MyGoSpeak"
	defaultSidebarWidth   float32 = 372
	minSidebarWidth       float32 = 310
	maxSidebarWidth       float32 = 480
	minMainWorkspaceWidth float32 = 400
	TopBarHeight                  = 52
)

var (
	colorSidebarBg         = s.Palette.Surface
	colorContentBg         = s.Palette.Background
	colorElevatedBg        = s.Palette.Surface
	colorElevatedHover     = s.Palette.SurfaceHover
	colorComposerBg        = s.Palette.Surface
	colorUserDockBg        = s.Palette.Background
	colorUserDockBorder    = s.Palette.Border
	colorMutedPillBg       = s.LightDark(s.Palette.Danger.Alpha(0.14), s.Palette.Danger.Alpha(0.24))
	colorMutedIcon         = s.Palette.Danger
	colorOnlineGreen       = s.Palette.Success
	colorHairline          = s.Palette.Border
	colorActiveChannelFill = s.LightDark(s.Palette.Accent.Alpha(0.11), s.Palette.Accent.Alpha(0.18))
	colorRowSelectFill     = s.LightDark(s.Palette.Text.Alpha(0.06), s.Palette.Text.Alpha(0.08))
	colorRowHoverSoft      = s.LightDark(s.Palette.Text.Alpha(0.03), s.Palette.Text.Alpha(0.05))
	colorDangerSurface     = s.LightDark(s.Palette.Danger.Alpha(0.12), s.Palette.Danger.Alpha(0.16))
	colorWarningSurface    = s.LightDark(s.Palette.Warning.Alpha(0.12), s.Palette.Warning.Alpha(0.16))
)

var (
	quickMotion   = ui.Animation{Duration: 140 * time.Millisecond}
	chevronMotion = ui.Animate(&ui.Transition{Animation: quickMotion, Pose: true})
	controlMotion = ui.Animate(&ui.Transition{Animation: quickMotion, Colors: true, Pose: true})

	overlayTransition  = ui.Animate(&ui.Transition{Animation: quickMotion, Opacity: true, Pose: true, Flip: true})
	panelMotion        = s.Of(overlayTransition, s.Enter(s.Opacity(0), s.Y(4)))
	dropdownMotion     = s.Of(overlayTransition, s.Enter(s.Opacity(0), s.Y(-4)))
	submenuMotion      = s.Of(overlayTransition, s.Enter(s.Opacity(0), s.X(-4)))
	liveControlsMotion = s.Of(panelMotion, s.Exit(s.Opacity(0), s.Y(4)))

	// Animating the dialog panel itself makes MyGo fade a window-sized layer.
	dialogSlide = s.Of(controlMotion, s.Enter(s.Y(4)), s.Exit(s.Y(4)))

	popoverSurface = s.Of(
		s.Radius(10),
		s.Background(colorUserDockBg),
		s.BorderWidth(1),
		s.BorderColor(colorUserDockBorder),
		s.Shadow(s.BoxShadow{Y: 8, Blur: 24, Color: s.RGBA(0, 0, 0, 0.28)}),
	)
)

// SessionService defines the TeamSpeak session operations consumed by the desktop UI.
type SessionService interface {
	DownloadArtwork(context.Context, uint64, teamspeak.Artwork) ([]byte, error)
	SendImage(context.Context, uint64, ts.ChannelID, *teamspeak.ImageUpload) error
	DownloadChannelImage(context.Context, uint64, ts.ChannelID, string) ([]byte, error)
	DownloadServerBanner(context.Context, uint64, uint64, ts.ChannelID, string) ([]byte, error)
	SetAccount(*teamspeak.AccountProfile, func(bookmarkID, address string) (bool, bool))
	Streams(uint64, uint64) (*stream.Streams, func(string), error)
	ForgetConnection(context.Context) error
	PublishProfile(ctx context.Context, gen, connection uint64, badges, matrix string) error
	MemberConnection(context.Context, teamspeak.MemberTarget) (teamspeak.ConnectionInfo, error)
	ActOnMember(context.Context, teamspeak.MemberTarget, teamspeak.MemberAction, string, time.Duration) error
	Snapshot() teamspeak.ServerSnapshot
	ConnectionLogs() []teamspeak.LogEntry
	SetStreamLogCallback(func())
	RoundTrip() (tsclient.RoundTripEstimate, bool)
	PacketLoss(ctx context.Context, gen, connection uint64) (incoming, outgoing *float64, err error)
	ServerVariables(ctx context.Context, gen, connection uint64) (ts.Properties, error)
	Connect(ctx context.Context, params teamspeak.ConnectParams) error
	Reconnect(ctx context.Context) error
	SetClientInfo(info string)
	Disconnect(ctx context.Context) error
	MoveToChannel(ctx context.Context, sessionGen uint64, channelID ts.ChannelID, password string) error
	MoveMembers(ctx context.Context, targets []teamspeak.MemberTarget, channelID ts.ChannelID, password string) error
	SendMessage(ctx context.Context, sessionGen uint64, target ts.TextMessageTarget, peerID ts.ClientID, message string) error
	SetMuteState(ctx context.Context, manualMic, speaker bool) error
	SetAway(ctx context.Context, away bool, message string) error
	OnChange(fn func(teamspeak.ServerSnapshot)) func()
}

// AudioService exposes live audio device enumeration, DSP settings, diagnostics, and app audio capture.
type AudioService interface {
	live.Playback
	SetMemberGains(gen, session uint64, gains map[ts.ClientID]audioengine.SpeakerGain)
	InputDevices() ([]audioengine.Device, error)
	OutputDevices() ([]audioengine.Device, error)
	Settings() storage.AudioConfig
	ApplySettings(settings storage.AudioConfig) error
	SetTransmission(mode string)
	SetPTT(down bool, tail time.Duration)
	MonitorMicrophone(context.Context, func(float64)) error
	SetDiagnostics(bool) error
	Stats() (audioengine.Stats, error)
	AudioApps() ([]audioengine.AudioApp, error)
	StartAppAudio(appID string) error
	StopAppAudio() error
	AppAudioState() (string, float64)
	SetAppAudioCallback(fn func(activeID string))
	SetVoiceNotifications(bool, func(uint64, uint64, string))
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
	uid       ts.UID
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
	shareAccount   *ui.Signal[bool]
	connectNow     bool
}

type deleteBookmarkState struct {
	open         *ui.Signal[bool]
	bookmarkID   string
	bookmarkName *ui.Signal[string]
}

// Stores groups the persistence stores used by Window.
type Stores struct {
	Profiles     *storage.ProfileStore
	Config       *storage.ConfigStore
	State        *storage.StateStore
	Secrets      SessionSecrets
	Dirs         storage.AppDirs
	LogsDir      string
	ChatImageDir string
}

// Window holds the desktop UI signals and builds the MyGo 1.0 retained native view.
type Window struct {
	audio         audioController
	ptt           pttState
	live          liveController
	memberVolumes *ui.Signal[map[string]storage.MemberVolume]
	memberPrompt  *ui.Signal[*memberPrompt]
	service       SessionService
	store         *storage.ProfileStore
	configStore   *storage.ConfigStore
	stateStore    *storage.StateStore
	secrets       SessionSecrets
	dirs          storage.AppDirs
	logsDir       string
	profile       *ui.Signal[storage.Profile]
	account       accountController
	mediaCtx      context.Context
	cancelMedia   context.CancelFunc
	bookmarkIcons map[string]ui.ImageSource
	artwork       map[teamspeak.Artwork]*artworkLoad
	artworkTick   uint64
	downloadSlots chan struct{}
	badges        *ui.Signal[map[string]myteamspeak.Badge]
	loadingBadges bool
	rawDispatch   func(func())

	ctx     context.Context
	cancel  context.CancelFunc
	closed  atomic.Bool
	mounted *ui.Context

	unsubscribe func()
	snapshot    *ui.Signal[teamspeak.ServerSnapshot]
	serverView  *ui.Signal[tsclient.ServerView]

	sidebarWidth      *ui.Signal[float32]
	sidebarSearch     *ui.Signal[string]
	bookmarksExpanded *ui.Signal[bool]
	quickAddress      *ui.Signal[string]
	quickNickname     *ui.Signal[string]

	language              *ui.Signal[string]
	setLocale             func(string)
	themeMode             *ui.Signal[int]
	lightTheme, darkTheme *ui.Signal[int]
	themeAccent           *ui.Signal[int]
	liquidGlass           *ui.Signal[bool]
	proxyConfig           *ui.Signal[storage.ProxyConfig]
	proxyApplying         *ui.Signal[bool]
	proxyRevision         uint64
	storageClearing       *ui.Signal[storageKindKey]
	memoryLimitEnabled    *ui.Signal[bool]
	memoryLimitMB         *ui.Signal[int]
	testProxyConn         func(context.Context, storage.ProxyConfig, string, string) netproxy.TestResult
	inspectSystemProxy    func(string) netproxy.SystemSummary
	glassEnabled          func() bool
	configLoaded          bool
	stateLoaded           bool
	flushConfig           func()
	flushState            func()

	serverOpen    *ui.Signal[bool]
	serverTab     *ui.Signal[int]
	treeExpanded  *ui.Set[treeNodeKey]
	treeSelection *ui.Set[treeNodeKey]
	memberDrag    *ui.Signal[*memberDrag]
	seenChannels  map[ts.ChannelID]bool

	composer       *richtext.Document
	composerHeight *ui.Signal[float32]
	draftImage     *ui.Signal[*draftImage]
	zoomImage      *ui.Signal[*chatImage]
	chatImageDir   string
	chatImages     map[string]*cachedChatImage
	chatImageTick  uint64

	imageBusy   *ui.Signal[bool]
	cancelImage context.CancelFunc

	cancelMute     context.CancelFunc
	manualMicMuted *ui.Signal[bool]
	micMuted       *ui.Signal[bool]
	speakerMuted   *ui.Signal[bool]
	away           *ui.Signal[bool]
	awayMessage    *ui.Signal[string]

	afkPopoverOpen *ui.Signal[bool]
	afkEditingMsg  *ui.Signal[bool]
	afkDraftMsg    *ui.Signal[string]

	connectForm    connectFormState
	passwordPrompt *ui.Signal[*channelMove]
	deleteConfirm  deleteBookmarkState
	settings       settingsState
	updates        updateSettings
	sounds         soundEffects

	pendingToasts []ui.Toast
	toastAvatars  map[string]avatarSource
}

// NewWindow constructs the main desktop Window state and binds to service updates.
func NewWindow(service SessionService, stores Stores, dispatch func(func())) *Window {
	if dispatch == nil {
		dispatch = func(fn func()) { fn() }
	}

	ctx, cancel := context.WithCancel(context.Background())

	defaults := storage.DefaultAudioConfig()
	proxyDefaults := storage.DefaultProxyConfig()
	memoryDefaults := storage.DefaultMemoryConfig()
	w := &Window{
		service:      service,
		ptt:          newPTTState(),
		store:        stores.Profiles,
		secrets:      stores.Secrets,
		dirs:         stores.Dirs,
		logsDir:      stores.LogsDir,
		chatImageDir: stores.ChatImageDir,
		configStore:  stores.Config,
		stateStore:   stores.State,
		profile:      ui.NewSignalFunc(storage.Profile{}, nil),

		artwork:           make(map[teamspeak.Artwork]*artworkLoad),
		chatImages:        make(map[string]*cachedChatImage),
		toastAvatars:      make(map[string]avatarSource),
		downloadSlots:     make(chan struct{}, 3),
		rawDispatch:       dispatch,
		ctx:               ctx,
		cancel:            cancel,
		snapshot:          ui.NewSignalFunc(teamspeak.ServerSnapshot{}, nil),
		serverView:        ui.NewSignalFunc(tsclient.ServerView{}, nil),
		sidebarWidth:      ui.NewSignal(defaultSidebarWidth),
		sidebarSearch:     ui.NewSignal(""),
		bookmarksExpanded: ui.NewSignal(true),
		quickAddress:      ui.NewSignal(""),
		quickNickname:     ui.NewSignal("TeamSpeakUser"),

		language:           ui.NewSignal(""),
		themeMode:          ui.NewSignal(0),
		lightTheme:         ui.NewSignal(0),
		darkTheme:          ui.NewSignal(0),
		themeAccent:        ui.NewSignal(0),
		liquidGlass:        ui.NewSignal(false),
		proxyConfig:        ui.NewSignalFunc(proxyDefaults, storage.ProxyConfig.Equal),
		proxyApplying:      ui.NewSignal(false),
		storageClearing:    ui.NewSignal(storageKindKey("")),
		memoryLimitEnabled: ui.NewSignal(memoryDefaults.LimitEnabled),
		memoryLimitMB:      ui.NewSignal(memoryDefaults.LimitMB),
		serverOpen:         ui.NewSignal(false),
		serverTab:          ui.NewSignal(0),
		treeExpanded:       ui.NewSet[treeNodeKey](),
		treeSelection:      ui.NewSet[treeNodeKey](),
		memberDrag:         ui.NewSignal[*memberDrag](nil),
		seenChannels:       make(map[ts.ChannelID]bool),
		composer:           richtext.NewDocument(richtext.Text{}),
		composerHeight:     ui.NewSignal[float32](0),
		draftImage:         ui.NewSignal[*draftImage](nil),
		zoomImage:          ui.NewSignal[*chatImage](nil),
		imageBusy:          ui.NewSignal(false),
		memberVolumes:      ui.NewSignalFunc(map[string]storage.MemberVolume{}, maps.Equal[map[string]storage.MemberVolume]),
		memberPrompt:       ui.NewSignal[*memberPrompt](nil),
		manualMicMuted:     ui.NewSignal(false),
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
			shareAccount:   ui.NewSignal(true),
			saveBookmark:   ui.NewSignal(true),
		},
		passwordPrompt: ui.NewSignal[*channelMove](nil),
		deleteConfirm: deleteBookmarkState{
			open:         ui.NewSignal(false),
			bookmarkName: ui.NewSignal(""),
		},
		updates: newUpdateSettings(),
		settings: settingsState{
			open:             ui.NewSignal(false),
			activeTab:        ui.NewSignal(settingsTabVoice),
			shareClientInfo:  ui.NewSignal(false),
			debugSection:     ui.NewSignal(debugConnection),
			searchQuery:      ui.NewSignal(""),
			inputDB:          ui.NewSignal(defaults.InputGainDB),
			outputDB:         ui.NewSignal(defaults.OutputGainDB),
			noiseSuppression: ui.NewSignal(defaults.NoiseSuppression),
			micLeveling:      ui.NewSignal(defaults.MicLeveling),
			echoCancellation: ui.NewSignal(defaults.EchoCancellation),
			autoLeveling:     ui.NewSignal(defaults.AutoLeveling),
			targetLUFS:       ui.NewSignal(defaults.TargetLUFS),
		},
	}

	if mygo.App.IsReady() {
		w.language.Set(configLanguageToTag(mygo.App.ChosenLocale()))
		w.setLocale = mygo.App.SetLocale
	}
	w.account = newAccountController(w, stores.Secrets)
	w.audio = newAudioController(&w.settings, w.dispatch, w.notifyError, w.snapshot.Peek)
	w.live = newLiveController(w)
	w.initSounds()
	w.mediaCtx, w.cancelMedia = context.WithCancel(ctx)
	if w.configStore != nil {
		w.loadConfig()
	}
	if w.stateStore != nil {
		w.loadState()
	}
	if w.store != nil {
		local, err := w.store.Load()
		if err != nil {
			w.pendingToasts = append(w.pendingToasts, ui.Toast{Title: locales.ReadProfileFailed(errorText(err)), Type: "error"})
		} else {
			w.showProfile(local, true)
		}
	}
	w.applyClientInfo()
	w.applySnapshot(service.Snapshot())
	w.unsubscribe = service.OnChange(func(snap teamspeak.ServerSnapshot) {
		w.dispatch(func() {
			w.applySnapshot(snap)
		})
	})
	return w
}

// Close cancels in-flight UI tasks, drops future updates, and unsubscribes from service updates.
func (w *Window) Close() {
	if w.flushConfig != nil {
		w.flushConfig()
	}
	if w.flushState != nil {
		w.flushState()
	}
	w.closed.Store(true)
	w.ptt.stop()
	w.sounds.stopSpeech()
	w.sounds.stopEffects()
	w.stopLive()
	w.cancel()
	w.account.close()
	w.audio.close()
	w.updates.close()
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
	w.notifyFailure("operation_failed", prefix, err)
}

func (w *Window) notifyFailure(kind, prefix string, err error) {
	err = errutil.Without(err, context.Canceled, teamspeak.ErrStaleSession)
	if err == nil {
		return
	}
	title := prefix
	if detail := errorText(err); detail != "" {
		title = locales.ErrorDetail(title, detail)
	}
	w.dispatch(func() {
		if errors.Is(err, errcode.PermissionsClientInsufficient) || errors.Is(err, errcode.PermissionsInsufficientGroupPower) || errors.Is(err, errcode.PermissionsInsufficientPermissionPower) {
			kind = "permission"
		}
		if kind != "" {
			w.sounds.notify(kind)
		}
		w.showToast(ui.Toast{Title: title, Type: "error"})
	})
}

func (w *Window) showToast(toast ui.Toast) {
	if w.mounted != nil {
		w.mounted.AddToast(toast)
	} else {
		w.pendingToasts = append(w.pendingToasts, toast)
	}
}

// View builds the native desktop interface once for MyGo 1.0.
func (w *Window) View() {
	c := ui.Current()
	w.mounted = c
	w.scheduleUpdateCheck(10 * time.Second)
	ui.OnCleanup(func() {
		w.mounted = nil
		w.updates.stopAutomaticCheck()
	})
	c.SetMenuPresentation(ui.PopoverMenus)
	c.SetTooltipStyle(s.Of(panelMotion, s.Radius(7), s.Padding(6, 10)))
	ui.Effect(w.applyTheme)
	ui.Watch(w.sounds.detectMutedSpeech, func(enabled, _ bool) {
		w.bindVoiceNotifications(enabled)
	})
	w.setupGlass()
	if win := mygo.CurrentWindow(); runtime.GOOS == "windows" && win != nil {
		ui.Watch(func() mygo.ThemeSource {
			if c.Theme().Dark || w.live.expanded.Get() {
				return mygo.ThemeDark
			}
			return mygo.ThemeLight
		}, func(theme, _ mygo.ThemeSource) { win.SetWindowButtonsTheme(theme) })
	}
	w.account.watchBadges()
	w.watchVoiceProfile()
	w.watchPTT()
	if w.configLoaded {
		w.restoreProxyConfig(w.proxyConfig.Peek())
		w.watchConfig()
	}
	if w.stateLoaded {
		w.watchState()
	}
	if pending := w.pendingToasts; len(pending) != 0 {
		w.pendingToasts = nil
		c.Post(func() {
			for _, toast := range pending {
				ui.Current().AddToast(toast)
			}
		})
	}

	var sidebar, workspace ui.Element
	ui.Split(w.sidebarWidth, func() { sidebar = w.renderSidebar() }, func() { workspace = w.renderMainWorkspace() }).
		Limits(ui.SplitLimits{FirstMin: minSidebarWidth, FirstMax: maxSidebarWidth, SecondMin: minMainWorkspaceWidth}).
		Reset(defaultSidebarWidth).
		Collapsed(w.live.fullscreen).
		Style(s.Width(s.Fill), s.Height(s.Fill)).
		OnKey(func(ev ui.KeyEvent) bool {
			if ev.Mods != 0 || sidebar.FocusWithin() || workspace.FocusWithin() {
				return false
			}
			switch ev.Key {
			case ui.KeyHome:
				w.sidebarWidth.Set(minSidebarWidth)
			case ui.KeyEnd:
				w.sidebarWidth.Set(maxSidebarWidth)
			default:
				return false
			}
			return true
		})

	w.renderLiveDialogs()
	w.renderImageViewer()
	w.renderConnectModal()
	w.renderChannelPasswordModal()
	w.renderSettingsDialog()
	w.renderDeleteBookmarkAlert()
	w.renderMemberPrompt()
	w.watchMemberGains()
	w.renderUpdateNotice()
	w.renderToastViewport()
}

func (w *Window) applySnapshot(snap teamspeak.ServerSnapshot) {
	previous := w.snapshot.Peek()
	if snap.Revision < previous.Revision {
		return
	}
	newSession := snap.SessionGen != previous.SessionGen
	newConnection := newSession || snap.ConnectionID != previous.ConnectionID
	w.sounds.muted, w.sounds.away = snap.SpeakerMuted, snap.Away
	if w.mounted != nil {
		w.soundChanges(previous, snap, newConnection)
	}
	if newConnection || snap.SelfChannelID != previous.SelfChannelID || snap.Status != ts.StatusConnected {
		w.serverOpen.Set(false)
		if w.audio.service != nil {
			w.audio.service.SetPTT(false, 0)
		}
		w.stopLive()
		w.live.picker.Set(nil)
		w.clearImage()
		w.zoomImage.Set(nil)
		clear(w.chatImages)
	}
	if newConnection || snap.Status != ts.StatusConnected {
		w.treeSelection.Clear()
		w.memberDrag.Set(nil)
		w.passwordPrompt.Set(nil)
	}
	if newConnection {
		w.serverTab.Set(0)
		w.memberPrompt.Set(nil)
		w.cancelMedia()
		w.mediaCtx, w.cancelMedia = context.WithCancel(w.ctx)
		clear(w.artwork)
	}
	if newSession {
		clear(w.seenChannels)
		w.treeExpanded.Clear()

		w.audio.appAudio.activeID.Set("")
		w.audio.appAudio.activeName.Set("")
	}

	if !newSession && w.mounted != nil {
		messages := historyDelta(previous.Messages, snap.Messages, func(m teamspeak.ChatMessage) uint64 { return m.ID })
		w.incomingMessages(messages, snap)
	}
	w.snapshot.Set(snap)
	if w.cancelMute == nil {
		w.applyMuteState(snap.MicrophoneMuted, snap.SpeakerMuted)
	}
	w.away.Set(snap.Away)
	w.awayMessage.Set(snap.AwayMessage)
	if nick := strings.TrimSpace(snap.SelfNickname()); nick != "" {
		w.quickNickname.Set(nick)
	}
	if snap.Status != ts.StatusConnected {
		w.audio.appAudio.activeID.Set("")
		w.audio.appAudio.activeName.Set("")
	}

	if newConnection || snap.View.Revision != previous.View.Revision || snap.View.Status != previous.View.Status || snap.SelfChannelID != previous.SelfChannelID {
		w.serverView.Set(snap.View)
		for _, key := range w.treeSelection.PeekKeys() {
			if key.kind != treeNodeMember {
				continue
			}
			m, ok := snap.View.Client(key.clientID)
			if !ok || m.ChannelID != key.channelID || m.UID == nil || *m.UID != key.uid {
				w.treeSelection.Delete(key)
			}
		}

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
			w.notifyError(locales.ConnectFailed(), errors.New(locales.ChooseIdentityFirst()))
			return
		}
		key, err := id.Parse()
		if err != nil {
			w.notifyError(locales.ReadIdentityFailed(), err)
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
			w.notifyFailure("connect_failed", locales.ConnectFailed(), err)
		}
	}()
}

func (w *Window) connectBookmark(bm storage.Bookmark) {
	w.connectWithParams(teamspeak.ConnectParams{
		BookmarkID:         bm.ID,
		Address:            bm.Address,
		Nickname:           bm.Nickname,
		ServerPassword:     bm.ServerPassword,
		DefaultChannel:     bm.DefaultChannel,
		ChannelPassword:    bm.ChannelPassword,
		DisableMyTeamSpeak: bm.DisableMyTeamSpeak,
	}, bm.IdentityID)
}

func (w *Window) reconnect() {
	if w.account.signingOut {
		return
	}
	ctx := w.ctx
	go func() {
		if err := w.service.Reconnect(ctx); err != nil {
			w.notifyFailure("connect_failed", locales.ReconnectFailed(), err)
		}
	}()
}

func (w *Window) disconnect() {
	ctx := w.ctx
	go func() {
		if err := w.service.Disconnect(ctx); err != nil {
			w.notifyError(locales.DisconnectFailed(), err)
		}
	}()
}

func (w *Window) applyMuteState(mic, speaker bool) {
	w.manualMicMuted.Set(mic)
	w.speakerMuted.Set(speaker)
	w.micMuted.Set(mic || speaker || w.snapshot.Peek().ChannelMuted)
}

func (w *Window) setMicrophoneMuted(muted bool) {
	w.setMuteState(muted, muted && w.speakerMuted.Peek())
}

func (w *Window) setSpeakerMuted(muted bool) {
	w.setMuteState(w.manualMicMuted.Peek(), muted)
}

func (w *Window) setMuteState(mic, speaker bool) {
	w.applyMuteState(mic, speaker)
	// Each request carries the full intent, so an older one can be discarded.
	if w.cancelMute != nil {
		w.cancelMute()
	}
	ctx, cancel := context.WithCancel(w.ctx)
	w.cancelMute = cancel
	go func() {
		err := w.service.SetMuteState(ctx, mic, speaker)
		w.dispatch(func() {
			if ctx.Err() == nil {
				cancel()
				w.cancelMute = nil
				snap := w.snapshot.Peek()
				w.applyMuteState(snap.MicrophoneMuted, snap.SpeakerMuted)
				w.notifyError(locales.MuteFailed(), err)
			}
		})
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
			w.notifyError(locales.AwayFailed(), err)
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
	w.audio.appAudio.open.Set(false)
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
	draft := w.composer.Text()
	body := chatMarkdown(draft)
	if body == "" {
		return
	}
	sessionGen := snap.SessionGen
	w.composer.SetText(richtext.Text{})
	version := w.composer.Version()

	ctx := w.ctx
	go func() {
		if err := w.service.SendMessage(ctx, sessionGen, ts.TextMessageTargetChannel, 0, body); err != nil {
			w.dispatch(func() {
				if w.snapshot.Peek().SessionGen == sessionGen && w.composer.Version() == version {
					w.composer.SetText(draft)
				}
			})
			w.notifyError(locales.SendFailed(), err)
		}
	}()
}

func (w *Window) closeDialogs() {
	w.closeQuickAudioPopovers()
	w.audio.appAudio.open.Set(false)
	w.afkPopoverOpen.Set(false)
	w.afkEditingMsg.Set(false)
	w.settings.open.Set(false)
	w.connectForm.open.Set(false)
	w.deleteConfirm.open.Set(false)
	w.passwordPrompt.Set(nil)
	w.memberPrompt.Set(nil)
	w.zoomImage.Set(nil)
	w.live.picker.Set(nil)
	w.updates.confirmRestart.Set(false)
}

func (w *Window) openConnectDialog(existing *storage.Bookmark) {
	w.closeDialogs()
	if existing != nil {
		w.connectForm.identityID.Set(existing.IdentityID)
		w.connectForm.editingID.Set(existing.ID)
		w.connectForm.name.Set(existing.Name)
		w.connectForm.address.Set(existing.Address)
		w.connectForm.nickname.Set(existing.Nickname)
		w.connectForm.serverPassword.Set(existing.ServerPassword)
		w.connectForm.defaultChannel.Set(existing.DefaultChannel)
		w.connectForm.shareAccount.Set(!existing.DisableMyTeamSpeak)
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
	w.connectForm.shareAccount.Set(true)
	w.connectForm.saveBookmark.Set(true)
	w.connectForm.connectNow = true
	w.connectForm.open.Set(true)
}

func (w *Window) requestDeleteBookmark(bm storage.Bookmark) {
	w.closeDialogs()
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
	w.audio.inputDevice.popoverOpen.Set(false)
	w.audio.outputDevice.popoverOpen.Set(false)
}

func (w *Window) openSettings() {
	w.settings.debugSection.Set(debugConnection)
	w.showSettings(settingsTabVoice)
}

func (w *Window) openConnectionLogs() {
	w.settings.debugSection.Set(debugLogs)
	w.showSettings(settingsTabDebug)
}

func (w *Window) showSettings(tab string) {
	w.closeDialogs()

	w.settings.activeTab.Set(tab)
	w.settings.searchQuery.Set("")
	w.settings.open.Set(true)
}

func configLanguageToTag(lang string) string {
	lang = strings.TrimSpace(lang)
	if lang == "" || strings.EqualFold(lang, storage.LanguageSystem) || !slices.Contains(locales.Catalog.Languages(), lang) {
		return ""
	}
	return lang
}

func tagToConfigLanguage(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return storage.LanguageSystem
	}
	return tag
}

func liveFromConfig(c storage.LiveConfig) live.Settings {
	codec := live.H264
	switch c.Codec {
	case storage.CodecH265:
		codec = live.HEVC
	case storage.CodecAV1:
		codec = live.AV1
	}
	return live.Settings{
		SoftwareOnly: c.SoftwareOnly,
		Backends: live.Backends{
			{Encoder: c.Backends.H264.Encoder, Decoder: c.Backends.H264.Decoder},
			{Encoder: c.Backends.H265.Encoder, Decoder: c.Backends.H265.Decoder},
			{Encoder: c.Backends.AV1.Encoder, Decoder: c.Backends.AV1.Decoder},
			{Decoder: c.Backends.VP8.Decoder},
			{Decoder: c.Backends.VP9.Decoder},
		},
		Codec:     codec,
		Height:    c.Height,
		FPS:       c.FPS,
		Kbps:      c.BitrateKbps,
		AudioKbps: c.AudioBitrateKbps,
		Limit:     c.ViewerLimit,
	}.Normalized()
}

func liveToConfig(s live.Settings) storage.LiveConfig {
	s = s.Normalized()
	codec := storage.CodecH264
	switch s.Codec {
	case live.HEVC:
		codec = storage.CodecH265
	case live.AV1:
		codec = storage.CodecAV1
	}
	return storage.LiveConfig{
		Codec:            codec,
		Height:           s.Height,
		FPS:              s.FPS,
		BitrateKbps:      s.Kbps,
		AudioBitrateKbps: s.AudioKbps,
		ViewerLimit:      s.Limit,
		SoftwareOnly:     s.SoftwareOnly,
		Backends: storage.LiveBackends{
			H264: storage.CodecBackend{Encoder: s.Backends[0].Encoder, Decoder: s.Backends[0].Decoder},
			H265: storage.CodecBackend{Encoder: s.Backends[1].Encoder, Decoder: s.Backends[1].Decoder},
			AV1:  storage.CodecBackend{Encoder: s.Backends[2].Encoder, Decoder: s.Backends[2].Decoder},
			VP8:  storage.CodecBackend{Decoder: s.Backends[3].Decoder},
			VP9:  storage.CodecBackend{Decoder: s.Backends[4].Decoder},
		},
	}
}

func (w *Window) loadConfig() {
	cfg, err := w.configStore.Load()
	if err != nil {
		// Do not fall back to voice activation if saved preferences are unreadable.
		w.ptt.mode.Set("")
		w.pendingToasts = append(w.pendingToasts, ui.Toast{Title: locales.ReadPrefsFailed(errorText(err)), Type: "error"})
		return
	}
	w.configLoaded = true
	w.language.Set(configLanguageToTag(cfg.Language))
	w.setUpdateChannel(cfg.UpdateChannel)
	w.settings.shareClientInfo.Set(cfg.Privacy.ShareClientInfo)
	w.live.settings.Set(liveFromConfig(cfg.Live))
	w.live.statsEnabled.Set(cfg.Live.StreamStats)
	w.themeMode.Set(themeModeFromConfig(cfg.Appearance.Mode))
	w.lightTheme.Set(themeIndex(lightThemes, cfg.Appearance.LightTheme))
	w.darkTheme.Set(themeIndex(darkThemes, cfg.Appearance.DarkTheme))
	w.themeAccent.Set(accentIndex(cfg.Appearance.Accent))
	w.liquidGlass.Set(cfg.Appearance.LiquidGlass)
	w.audio.syncConfig(cfg.Audio)
	w.ptt.load(cfg.Transmission)
	w.sounds.load(cfg.Sounds)
	w.proxyConfig.Set(cfg.Proxy.Clone())
	w.memoryLimitEnabled.Set(cfg.Memory.LimitEnabled)
	w.memoryLimitMB.Set(cfg.Memory.LimitMB)
	applyGoMemoryLimit(cfg.Memory.LimitEnabled, cfg.Memory.LimitMB)
}

func (w *Window) watchConfig() {
	c := ui.Current()
	first := true
	ui.WatchFunc(func() storage.Config {
		liveCfg := liveToConfig(w.live.settings.Get())
		liveCfg.StreamStats = w.live.statsEnabled.Get()
		return storage.Config{
			Language:      tagToConfigLanguage(w.language.Get()),
			UpdateChannel: w.updates.channel.Get(),
			Privacy: storage.PrivacyConfig{
				ShareClientInfo: w.settings.shareClientInfo.Get(),
			},
			Appearance: storage.AppearanceConfig{
				Mode:        themeModeToConfig(w.themeMode.Get()),
				LightTheme:  lightThemes[w.lightTheme.Get()].key,
				DarkTheme:   darkThemes[w.darkTheme.Get()].key,
				Accent:      strings.ToLower(accentNames[w.themeAccent.Get()]),
				LiquidGlass: w.liquidGlass.Get(),
			},
			Audio:        w.audio.appliedAudio.Get(),
			Transmission: w.ptt.config(),
			Sounds:       w.sounds.config(),
			Live:         liveCfg,
			Proxy:        w.proxyConfig.Get().Clone(),
			Memory: storage.MemoryConfig{
				LimitEnabled: w.memoryLimitEnabled.Get(),
				LimitMB:      w.memoryLimitMB.Get(),
			},
		}
	}, func(next, prev storage.Config) {
		if first {
			first = false
			return
		}
		save := func() {
			w.flushConfig = nil
			w.notifyError(locales.SavePrefsFailed(), w.configStore.Save(next))
		}
		if next.Memory.LimitMB != prev.Memory.LimitMB || next.Sounds.Volume != prev.Sounds.Volume || next.Transmission.ReleaseMS != prev.Transmission.ReleaseMS {
			cancel := c.After(200*time.Millisecond, save)
			ui.OnCleanup(cancel)
			w.flushConfig = save
			return
		}
		save()
	}, nil)
}

func (w *Window) loadState() {
	st, err := w.stateStore.Load()
	if err != nil {
		w.pendingToasts = append(w.pendingToasts, ui.Toast{Title: locales.ReadPrefsFailed(errorText(err)), Type: "error"})
		return
	}
	w.stateLoaded = true
	if st.SidebarWidth > 0 {
		w.sidebarWidth.Set(max(minSidebarWidth, min(maxSidebarWidth, st.SidebarWidth)))
	}
	w.bookmarksExpanded.Set(!st.BookmarksCollapsed)
	w.memberVolumes.Set(st.MemberVolumes)
	// Apply manual mute before the first connection can start capturing audio.
	if st.MicrophoneMuted || st.SpeakerMuted {
		if err := w.service.SetMuteState(w.ctx, st.MicrophoneMuted, st.SpeakerMuted); err != nil {
			w.pendingToasts = append(w.pendingToasts, ui.Toast{Title: locales.RestoreMuteFailed(errorText(err)), Type: "error"})
		}
	}
}

func (w *Window) watchState() {
	c := ui.Current()
	first := true
	ui.WatchFunc(func() storage.State {
		return storage.State{
			SidebarWidth:       w.sidebarWidth.Get(),
			BookmarksCollapsed: !w.bookmarksExpanded.Get(),
			MicrophoneMuted:    w.manualMicMuted.Get(),
			SpeakerMuted:       w.speakerMuted.Get(),
			MemberVolumes:      w.memberVolumes.Get(),
		}
	}, func(next, prev storage.State) {
		if first {
			first = false
			return
		}
		save := func() {
			w.flushState = nil
			w.notifyError(locales.SavePrefsFailed(), w.stateStore.Save(next))
		}
		if next.SidebarWidth != prev.SidebarWidth || !maps.Equal(next.MemberVolumes, prev.MemberVolumes) {
			cancel := c.After(200*time.Millisecond, save)
			ui.OnCleanup(cancel)
			w.flushState = save
			return
		}
		save()
	}, nil)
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
		w.quickConnect(query, w.defaultNickname())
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
	w.quickConnect(addr, nick)
}

func (w *Window) quickConnect(addr, nick string) {
	w.connectWithParams(teamspeak.ConnectParams{
		Address:            addr,
		Nickname:           nick,
		DisableMyTeamSpeak: myTeamSpeakDisabled(w.profile.Peek().Bookmarks, addr),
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

func (w *Window) saveBookmarks(next []storage.Bookmark) bool {
	p := w.profile.Peek()
	p.Bookmarks = next
	return w.account.saveProfile(p)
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
		return locales.Connected()
	case reconnecting:
		return locales.Reconnecting()
	case status == ts.StatusConnecting:
		return locales.ConnectingStatus()
	default:
		return locales.Disconnected()
	}
}

func ternaryString(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}
