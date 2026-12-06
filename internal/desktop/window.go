package desktop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

const defaultChannelPaneWidth = 264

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

// AudioSettingsService exposes live audio device enumeration, DSP settings, and diagnostics.
type AudioSettingsService interface {
	InputDevices() ([]audioengine.Device, error)
	OutputDevices() ([]audioengine.Device, error)
	Settings() storage.AudioSettings
	ApplySettings(settings storage.AudioSettings) error
	Stats() (audioengine.Stats, error)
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
	autoLeveling        bool
	stats               audioengine.Stats
	hasStats            bool
}

type detailDialogState struct {
	open        bool
	sessionGen  uint64
	kind        detailTargetKind
	channelID   ts.ChannelID
	clientID    ts.ClientID
	loading     bool
	channelInfo *ts.Channel
	loadError   string
}

type palette struct {
	railBackground    ui.Color
	sidebarBackground ui.Color
	chatBackground    ui.Color
	subtleBorder      ui.Color
	activeRowFill     ui.Color
	composerFill      ui.Color
}

func makePalette(t *ui.Theme) palette {
	if t.Dark {
		return palette{
			railBackground:    t.Background.Mix(ui.RGB(0, 0, 0), 0.35),
			sidebarBackground: t.Background.Mix(t.Surface, 0.45),
			chatBackground:    t.Background,
			subtleBorder:      t.Border.Alpha(0.55),
			activeRowFill:     t.Accent.Alpha(0.16),
			composerFill:      t.Surface,
		}
	}
	return palette{
		railBackground:    t.Surface.Mix(t.Border, 0.18),
		sidebarBackground: t.Background.Mix(t.Surface, 0.65),
		chatBackground:    t.Background,
		subtleBorder:      t.Border.Alpha(0.7),
		activeRowFill:     t.Accent.Alpha(0.12),
		composerFill:      t.Surface,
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

	channelPaneWidth float32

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
	chatList       ui.ListState
	composerText   string
	composerHandle ui.Handle

	micMuted     bool
	speakerMuted bool

	connectForm    connectFormState
	passwordPrompt passwordPromptState
	detailDialog   detailDialogState
	audioModal     audioSettingsModalState

	pendingToasts []string
}

// NewWindow constructs the main desktop Window state and binds to service updates.
func NewWindow(service Service, bookmarks *storage.BookmarkStore, dispatch func(func())) *Window {
	if dispatch == nil {
		dispatch = func(fn func()) { fn() }
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &Window{
		service:          service,
		bookmarks:        bookmarks,
		rawDispatch:      dispatch,
		ctx:              ctx,
		cancel:           cancel,
		channelPaneWidth: defaultChannelPaneWidth,
		selectedTreeRow:  -1,
		seenChannels:     make(map[ts.ChannelID]bool),
		chatList:         ui.ListState{FollowEnd: true},
	}
	w.treeState.List.Selected = &w.selectedTreeRow

	if bookmarks != nil {
		loaded, err := bookmarks.Load()
		if err != nil {
			w.pendingToasts = append(w.pendingToasts, "读取书签失败："+err.Error())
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
	w.audioService = audio
	w.audioStore = store
}

// Close cancels in-flight UI tasks, drops future updates, and unsubscribes from service updates.
func (w *Window) Close() {
	w.closed.Store(true)
	w.cancel()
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

// View renders the complete three-column desktop interface for MyGo.
func (w *Window) View(c *ui.Context) {
	if len(w.pendingToasts) > 0 {
		for _, msg := range w.pendingToasts {
			c.Toast(msg)
		}
		w.pendingToasts = nil
	}

	p := makePalette(c.Theme())

	ui.Row(c).Fill().Background(p.chatBackground).Children(func() {
		w.renderServerRail(c, p)

		ui.Split(c, &w.channelPaneWidth,
			func() { w.renderChannelColumn(c, p) },
			func() { w.renderChatPane(c, p) },
		).Grow(1).FillHeight().SplitLimits(ui.SplitLimits{
			FirstMin:  210,
			FirstMax:  380,
			SecondMin: 360,
		})
	})

	w.renderConnectModal(c)
	w.renderChannelPasswordModal(c)
	w.renderDetailModal(c)
	w.renderAudioSettingsModal(c)
}

func (w *Window) applySnapshot(snap teamspeak.ServerSnapshot) {
	if snap.SessionGen != w.lastSessionGen {
		w.lastSessionGen = snap.SessionGen
		w.lastViewRev = 0
		w.lastSelfChannel = 0
		w.lastSeenMsgID = 0
		w.privatePeerID = 0
		w.privatePeer = ""
		if w.chatTab == 2 {
			w.chatTab = 0
		}
		w.selectedTreeRow = -1
		clear(w.seenChannels)
		w.treeState.Generation++
		w.passwordPrompt.open = false
		if w.detailDialog.open && w.detailDialog.sessionGen != snap.SessionGen {
			w.detailDialog.open = false
		}
	}

	w.snapshot = snap
	w.micMuted = snap.MicrophoneMuted
	w.speakerMuted = snap.SpeakerMuted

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

	// Automatically surface the latest incoming private conversation peer by message ID.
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
		}
	}
}

func (w *Window) notifyError(prefix string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, teamspeak.ErrStaleSession) {
		return
	}
	w.dispatch(func() {
		w.pendingToasts = append(w.pendingToasts, fmt.Sprintf("%s：%v", prefix, err))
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

func (w *Window) openDetailForSelection() {
	if w.selectedTreeRow >= 0 && w.selectedTreeRow < w.treeState.Rows() {
		item := w.treeState.Item(w.selectedTreeRow)
		switch item.kind {
		case treeNodeChannel:
			w.openChannelDetail(item.channelID)
			return
		case treeNodeMember:
			w.openMemberDetail(item.clientID)
			return
		}
	}
	w.openServerDetail()
}

func (w *Window) openServerDetail() {
	w.detailDialog = detailDialogState{
		open:       true,
		sessionGen: w.snapshot.SessionGen,
		kind:       detailTargetServer,
	}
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

func (w *Window) openMemberDetail(clientID ts.ClientID) {
	w.detailDialog = detailDialogState{
		open:       true,
		sessionGen: w.snapshot.SessionGen,
		kind:       detailTargetMember,
		clientID:   clientID,
	}
}

func (w *Window) openChannelDetail(channelID ts.ChannelID) {
	gen := w.snapshot.SessionGen
	w.detailDialog = detailDialogState{
		open:       true,
		sessionGen: gen,
		kind:       detailTargetChannel,
		channelID:  channelID,
		loading:    w.snapshot.Status == ts.StatusConnected,
	}
	if w.snapshot.Status != ts.StatusConnected {
		return
	}

	ctx := w.ctx
	go func() {
		info, err := w.service.ChannelDetails(ctx, gen, channelID)
		w.dispatch(func() {
			if !w.detailDialog.open ||
				w.detailDialog.sessionGen != gen ||
				w.detailDialog.kind != detailTargetChannel ||
				w.detailDialog.channelID != channelID {
				return
			}
			w.detailDialog.loading = false
			if err != nil {
				w.detailDialog.loadError = err.Error()
				return
			}
			w.detailDialog.channelInfo = &info
		})
	}()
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
		return "在线"
	case reconnecting:
		return "重连中"
	case status == ts.StatusConnecting:
		return "连接中"
	default:
		return "离线"
	}
}
