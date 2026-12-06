package desktop

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/audioengine"
	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

const (
	defaultChannelPaneWidth = 264
	actionTimeout           = 15 * time.Second
)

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
	channelID   ts.ChannelID
	channelName string
	password    string
}

// AudioSettingsService exposes live audio device enumeration and DSP configuration.
type AudioSettingsService interface {
	InputDevices() ([]audioengine.Device, error)
	OutputDevices() ([]audioengine.Device, error)
	Settings() storage.AudioSettings
	ApplySettings(settings storage.AudioSettings) error
	Stats() (audioengine.Stats, error)
}

type audioSettingsModalState struct {
	open                bool
	inputDevices        []audioengine.Device
	outputDevices       []audioengine.Device
	inputLabels         []string
	outputLabels        []string
	selectedInputLabel  string
	selectedOutputLabel string
	noiseSuppression    bool
	autoLeveling        bool
	targetLUFS          float64
	stats               audioengine.Stats
	hasStats            bool
}

type detailDialogState struct {
	open        bool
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
	service      teamspeak.Service
	bookmarks    *storage.BookmarkStore
	audioService AudioSettingsService
	audioStore   *storage.AudioSettingsStore
	dispatch     func(func())

	unsubscribe func()

	savedBookmarks []storage.Bookmark
	snapshot       teamspeak.ServerSnapshot

	channelPaneWidth float32

	treeState       ui.OutlineState[treeNodeKey]
	selectedTreeRow int
	seenChannels    map[ts.ChannelID]bool
	lastViewRev     uint64
	lastSelfChannel ts.ChannelID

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
func NewWindow(service teamspeak.Service, bookmarks *storage.BookmarkStore, dispatch func(func())) *Window {
	if dispatch == nil {
		dispatch = func(fn func()) { fn() }
	}

	w := &Window{
		service:          service,
		bookmarks:        bookmarks,
		dispatch:         dispatch,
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

// Close releases subscriptions held by the Window.
func (w *Window) Close() {
	if w.unsubscribe != nil {
		w.unsubscribe()
		w.unsubscribe = nil
	}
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
	prevMsgCount := len(w.snapshot.Messages)
	w.snapshot = snap
	w.micMuted = snap.MicrophoneMuted
	w.speakerMuted = snap.SpeakerMuted

	if snap.View.Revision != w.lastViewRev || snap.SelfChannelID != w.lastSelfChannel {
		w.lastViewRev = snap.View.Revision
		w.lastSelfChannel = snap.SelfChannelID
		w.treeState.Generation++

		for _, ch := range snap.View.Channels() {
			if !w.seenChannels[ch.ID] {
				w.seenChannels[ch.ID] = true
				w.treeState.Open.Add(treeNodeKey{kind: treeNodeChannel, channelID: ch.ID})
			}
		}
	}

	// Automatically surface the latest incoming private conversation peer if none is active yet.
	if len(snap.Messages) > prevMsgCount {
		for _, msg := range snap.Messages[prevMsgCount:] {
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
}

func (w *Window) notifyError(prefix string, err error) {
	if err == nil {
		return
	}
	w.dispatch(func() {
		w.pendingToasts = append(w.pendingToasts, fmt.Sprintf("%s：%v", prefix, err))
	})
}

func (w *Window) notifyInfo(message string) {
	w.dispatch(func() {
		w.pendingToasts = append(w.pendingToasts, message)
	})
}

func (w *Window) connectWithParams(params teamspeak.ConnectParams) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
		if err := w.service.Connect(ctx, params); err != nil {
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
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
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
			channelID:   ch.ID,
			channelName: ch.Name,
		}
		return
	}
	w.joinChannel(ch.ID, "")
}

func (w *Window) joinChannel(channelID ts.ChannelID, password string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
		if err := w.service.MoveToChannel(ctx, channelID, password); err != nil {
			w.notifyError("切换频道失败", err)
		}
	}()
}

func (w *Window) setMicrophoneMuted(muted bool) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
		if err := w.service.SetMicrophoneMuted(ctx, muted); err != nil {
			w.notifyError("切换闭麦失败", err)
		}
	}()
}

func (w *Window) setSpeakerMuted(muted bool) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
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

	target, peerID := w.activeChatTarget()
	w.composerText = ""

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
		if err := w.service.SendMessage(ctx, target, peerID, body); err != nil {
			w.notifyError("发送失败", err)
		}
	}()
}

func (w *Window) activeChatTarget() (ts.TextMessageTarget, ts.ClientID) {
	switch w.chatTab {
	case 1:
		return ts.TextMessageTargetServer, 0
	case 2:
		if w.privatePeerID != 0 {
			return ts.TextMessageTargetClient, w.privatePeerID
		}
		return ts.TextMessageTargetChannel, 0
	default:
		return ts.TextMessageTargetChannel, 0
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
		open: true,
		kind: detailTargetServer,
	}
}

func (w *Window) openAudioSettings() {
	settings := storage.DefaultAudioSettings()
	var inputs, outputs []audioengine.Device
	var stats audioengine.Stats
	var hasStats bool

	if w.audioService != nil {
		settings = w.audioService.Settings()
		if list, err := w.audioService.InputDevices(); err == nil {
			inputs = list
		}
		if list, err := w.audioService.OutputDevices(); err == nil {
			outputs = list
		}
		if st, err := w.audioService.Stats(); err == nil {
			stats = st
			hasStats = true
		}
	}

	inputLabels, selectedIn := buildDeviceOptions(inputs, settings.InputDeviceID)
	outputLabels, selectedOut := buildDeviceOptions(outputs, settings.OutputDeviceID)

	w.audioModal = audioSettingsModalState{
		open:                true,
		inputDevices:        inputs,
		outputDevices:       outputs,
		inputLabels:         inputLabels,
		outputLabels:        outputLabels,
		selectedInputLabel:  selectedIn,
		selectedOutputLabel: selectedOut,
		noiseSuppression:    settings.NoiseSuppression,
		autoLeveling:        settings.AutoLeveling,
		targetLUFS:          settings.TargetLUFS,
		stats:               stats,
		hasStats:            hasStats,
	}
}

func (w *Window) refreshAudioStats() {
	if w.audioService == nil {
		return
	}
	if st, err := w.audioService.Stats(); err == nil {
		w.audioModal.stats = st
		w.audioModal.hasStats = true
	}
}

func (w *Window) applyAudioModalSettings() {
	next := storage.AudioSettings{
		InputDeviceID:    resolveDeviceID(w.audioModal.inputDevices, w.audioModal.inputLabels, w.audioModal.selectedInputLabel),
		OutputDeviceID:   resolveDeviceID(w.audioModal.outputDevices, w.audioModal.outputLabels, w.audioModal.selectedOutputLabel),
		NoiseSuppression: w.audioModal.noiseSuppression,
		AutoLeveling:     w.audioModal.autoLeveling,
		TargetLUFS:       w.audioModal.targetLUFS,
	}
	if next.TargetLUFS == 0 {
		next.TargetLUFS = storage.DefaultTargetLUFS
	}

	if w.audioStore != nil {
		if err := w.audioStore.Save(next); err != nil {
			w.notifyError("保存音频设置失败", err)
		}
	}
	if w.audioService != nil {
		go func() {
			if err := w.audioService.ApplySettings(next); err != nil {
				w.notifyError("应用音频设置失败", err)
			}
		}()
	}
}

const defaultDeviceOptionLabel = "系统默认"

func buildDeviceOptions(devices []audioengine.Device, selectedID string) ([]string, string) {
	labels := make([]string, 0, len(devices)+1)
	labels = append(labels, defaultDeviceOptionLabel)
	selected := defaultDeviceOptionLabel

	for _, dev := range devices {
		label := dev.Name
		if label == "" {
			label = dev.ID
		}
		if dev.IsDefault {
			label += " (默认)"
		}
		labels = append(labels, label)
		if selectedID != "" && dev.ID == selectedID {
			selected = label
		}
	}
	return labels, selected
}

func resolveDeviceID(devices []audioengine.Device, labels []string, selectedLabel string) string {
	if selectedLabel == "" || selectedLabel == defaultDeviceOptionLabel {
		return ""
	}
	for i := 1; i < len(labels) && i-1 < len(devices); i++ {
		if labels[i] == selectedLabel {
			return devices[i-1].ID
		}
	}
	return ""
}

func (w *Window) openMemberDetail(clientID ts.ClientID) {
	w.detailDialog = detailDialogState{
		open:     true,
		kind:     detailTargetMember,
		clientID: clientID,
	}
}

func (w *Window) openChannelDetail(channelID ts.ChannelID) {
	w.detailDialog = detailDialogState{
		open:      true,
		kind:      detailTargetChannel,
		channelID: channelID,
		loading:   w.snapshot.Status == ts.StatusConnected,
	}
	if w.snapshot.Status != ts.StatusConnected {
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
		info, err := w.service.ChannelDetails(ctx, channelID)
		w.dispatch(func() {
			if !w.detailDialog.open || w.detailDialog.kind != detailTargetChannel || w.detailDialog.channelID != channelID {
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
