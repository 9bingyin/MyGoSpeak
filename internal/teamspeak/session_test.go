package teamspeak

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/errcode"
	"github.com/honeybbq/teamspeak-go/identity"
)

func TestShareConnectionInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		read := shareConnectionInfo(func(ctx context.Context) (ConnectionInfo, error) {
			calls++
			if calls == 1 {
				return ConnectionInfo{}, context.DeadlineExceeded
			}
			time.Sleep(time.Second)
			return ConnectionInfo{outgoingSpeechLoss: new(0.0)}, nil
		})
		if _, err := read(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				info, err := read(t.Context())
				if err != nil || info.outgoingSpeechLoss == nil || *info.outgoingSpeechLoss != 0 {
					t.Errorf("sample: %v, %v", info.outgoingSpeechLoss, err)
				}
			})
		}
		wg.Wait()
		if calls != 2 {
			t.Fatalf("concurrent readers made %d requests", calls-1)
		}
		time.Sleep(ConnectionInfoInterval)
		if _, err := read(t.Context()); err != nil || calls != 3 {
			t.Fatalf("refresh: calls=%d err=%v", calls, err)
		}
	})
}

func TestMoveClientIDs(t *testing.T) {
	targets := []MemberTarget{
		{Generation: 1, Session: 2, ID: 3, UID: "alice", FromChannel: 10},
		{Generation: 1, Session: 2, ID: 4, UID: "bob", FromChannel: 10},
	}
	clients := map[ts.ClientID]ts.ClientEntry{
		3: {ID: 3, UID: new(ts.UID("alice")), ChannelID: 10},
		4: {ID: 4, UID: new(ts.UID("bob")), ChannelID: 20},
	}
	lookup := func(id ts.ClientID) (ts.ClientEntry, bool) { m, ok := clients[id]; return m, ok }
	ids, err := moveClientIDs(targets, 20, lookup)
	if err != nil || !slices.Equal(ids, []ts.ClientID{3}) {
		t.Fatalf("member already in the destination was not skipped: %v, %v", ids, err)
	}
	for _, stale := range []ts.ClientEntry{
		{ID: 4, UID: new(ts.UID("other")), ChannelID: 10},
		{ID: 4, UID: new(ts.UID("bob")), ChannelID: 30},
		{ID: 4, ChannelID: 10},
	} {
		clients[4] = stale
		if ids, err := moveClientIDs(targets, 20, lookup); !errors.Is(err, ErrMemberGone) || len(ids) != 0 {
			t.Fatalf("stale move was not rejected: %v, %v", ids, err)
		}
	}
	targets[1].Session++
	if _, err := moveClientIDs(targets, 20, lookup); !errors.Is(err, ErrStaleSession) {
		t.Fatalf("mixed sessions: %v", err)
	}
}

func TestSessionAccountPolicyCanReadSession(t *testing.T) {
	type provider struct {
		ProfileProvider
		data []byte
	}
	s := NewSession(nil)
	s.lastParams = ConnectParams{BookmarkID: "saved", Address: "server.local"}
	account := &AccountProfile{ProfileProvider: provider{data: []byte{1}}}
	s.account, s.shareAccount = account, true
	s.SetAccount(account, func(id, address string) (bool, bool) {
		_ = s.Snapshot()
		return id != "saved" || address != "server.local", true
	})
	if !s.shareAccount {
		t.Fatal("unchanged provider was revoked")
	}
	s.SetAccount(&AccountProfile{ProfileProvider: provider{data: []byte{2}}}, nil)
	if s.shareAccount {
		t.Fatal("changing providers must revoke sharing until the next handshake")
	}
}

func TestSessionValidationAndErrorsAreEnglishOrRawSDK(t *testing.T) {
	sess := NewSession(nil)
	ctx := context.Background()

	if err := sess.Connect(ctx, ConnectParams{Nickname: "Alice"}); !errors.Is(err, ErrEmptyAddress) {
		t.Fatalf("expected ErrEmptyAddress, got %v", err)
	}
	if err := sess.Connect(ctx, ConnectParams{Address: "127.0.0.1:9987"}); !errors.Is(err, ErrEmptyNickname) {
		t.Fatalf("expected ErrEmptyNickname, got %v", err)
	}
	if err := sess.Reconnect(ctx); !errors.Is(err, ErrNoPreviousConn) {
		t.Fatalf("expected ErrNoPreviousConn, got %v", err)
	}
	if err := sess.SendMessage(ctx, 0, ts.TextMessageTargetChannel, 0, "hi"); !errors.Is(err, ts.ErrNotConnected) {
		t.Fatalf("expected ts.ErrNotConnected, got %v", err)
	}
	if err := sess.MoveToChannel(ctx, 99, 1, ""); !errors.Is(err, ErrStaleSession) {
		t.Fatalf("expected ErrStaleSession for mismatched generation, got %v", err)
	}
}

func TestServerUIDFollowsHandshake(t *testing.T) {
	s := NewSession(nil)
	trace := s.serverTrace(s.Snapshot().SessionGen)
	start := tsclient.SessionStartInfo{Capabilities: ts.ServerCapabilities{UIDAlgorithm: ts.UIDSHA256}}
	for _, key := range []string{"first key", "reconnected key"} {
		trace.HandshakeDone(tsclient.HandshakeDoneInfo{ServerPublicKey: key})
		trace.SessionStart(start)
		if s.Snapshot().ServerUID != string(identity.UID(key, identity.UIDSHA256)) {
			t.Fatal("missing server UID after handshake without virtualserver_unique_identifier")
		}
	}
	start.Capabilities.ServerUID = "explicit"
	trace.SessionStart(start)
	if s.Snapshot().ServerUID != "explicit" {
		t.Fatal("ignored server-provided UID")
	}
	if err := s.Disconnect(t.Context()); err != nil {
		t.Fatal(err)
	}
	trace.SessionStart(start)
	if s.Snapshot().ServerUID != "" {
		t.Fatal("previous connection restored its server UID")
	}
}

func TestSessionReportsConnectingImmediatelyAndCapturesDebugLogs(t *testing.T) {
	sess := NewSession(nil)

	var (
		mu            sync.Mutex
		sawBadDisconn bool
		logArrivedCh  = make(chan struct{}, 1)
	)
	unsub := sess.OnChange(func(snap ServerSnapshot) {
		mu.Lock()
		defer mu.Unlock()
		if snap.Status == ts.StatusDisconnected && len(snap.ConnectLogs) > 0 && snap.LastError == "" {
			sawBadDisconn = true
		}
		logs := snap.ConnectLogs
		if snap.Status == ts.StatusConnecting && len(logs) > 0 && strings.Contains(logs[len(logs)-1].Line, "level=DEBUG") {
			select {
			case logArrivedCh <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	id, err := identity.Generate(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		// Unused local UDP port triggers immediate resolve + handshake packets & debug logs.
		done <- sess.Connect(ctx, ConnectParams{
			Identity: id, Address: "127.0.0.1:19987",
			Nickname: "Alice",
		})
	}()

	select {
	case <-logArrivedCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("expected teamspeak-go debug logs during Connect")
	}

	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected Connect error after cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if sawBadDisconn {
		t.Fatalf("saw unexpected StatusDisconnected while connect logs were streaming")
	}
	if snap := sess.Snapshot(); snap.Status != ts.StatusDisconnected {
		t.Fatalf("expected StatusDisconnected after cancel, got %v", snap.Status)
	}
}

type fakeVoiceController struct {
	mu       sync.Mutex
	micMuted bool
	spkMuted bool
	delay    time.Duration
	events   []string
	onDetach func()
}

func (f *fakeVoiceController) record(ev string) {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
}

func (f *fakeVoiceController) AttachClient(uint64, uint64, *tsclient.Client, func(context.Context) (*float64, error)) {
}
func (f *fakeVoiceController) DetachClient(*tsclient.Client) {
	if f.onDetach != nil {
		f.onDetach()
	}
	f.record("detach")
}
func (f *fakeVoiceController) SetMicrophoneMuted(muted bool) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	f.micMuted = muted
	if muted {
		f.events = append(f.events, "mic:true")
	} else {
		f.events = append(f.events, "mic:false")
	}
	f.mu.Unlock()
}
func (f *fakeVoiceController) SetSpeakerMuted(muted bool) {
	f.mu.Lock()
	f.spkMuted = muted
	f.mu.Unlock()
}
func (f *fakeVoiceController) SetCallbacks(func(map[ts.ClientID]bool), func(error)) {
}
func (f *fakeVoiceController) Close() error { return nil }

func TestSessionConcurrentAFKAndMicMuteConvergesVoiceState(t *testing.T) {
	vc := &fakeVoiceController{delay: time.Millisecond}
	sess := NewSession(vc)
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 30 {
			_ = sess.SetMuteState(ctx, i%2 == 0, false)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 30 {
			_ = sess.SetAway(ctx, i%2 == 0, "busy")
		}
	}()
	wg.Wait()

	snap := sess.Snapshot()
	wantMuted := snap.MicrophoneMuted || snap.Away
	vc.mu.Lock()
	gotMuted := vc.micMuted
	vc.mu.Unlock()
	if gotMuted != wantMuted {
		t.Fatalf("voice mic mute diverged from session state: away=%v mic=%v voiceMuted=%v", snap.Away, snap.MicrophoneMuted, gotMuted)
	}
}

func TestSessionAwayClearedOnDisconnectAndServerSwitch(t *testing.T) {
	vc := &fakeVoiceController{}
	sess := NewSession(vc)
	ctx := context.Background()

	// Explicit Disconnect clears local away status & message and unmutes voice.
	if err := sess.SetAway(ctx, true, "午休中"); err != nil {
		t.Fatalf("SetAway: %v", err)
	}
	if err := sess.Disconnect(ctx); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	snap := sess.Snapshot()
	if snap.Away || snap.AwayMessage != "" {
		t.Fatalf("expected Disconnect to clear away state, got %+v", snap)
	}
	if vc.micMuted {
		t.Fatalf("expected Disconnect clearing away to restore unmuted mic")
	}

	// Switching from Server A to Server B must clear away status before connecting to B.
	sess.mu.Lock()
	sess.hasLastParams = true
	sess.lastParams = ConnectParams{Address: "server-a.local:9987", Nickname: "Alice"}
	sess.mu.Unlock()
	if err := sess.SetAway(ctx, true, "仅在 A 离开"); err != nil {
		t.Fatalf("SetAway before switch: %v", err)
	}

	connectCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_ = sess.Connect(connectCtx, ConnectParams{Address: "127.0.0.1:19988", Nickname: "Alice"})

	snap = sess.Snapshot()
	if snap.Away || snap.AwayMessage != "" {
		t.Fatalf("expected switching servers to clear away state, got %+v", snap)
	}
}

func TestSessionClientStateSyncOrderNoUnmuteAndDisconnectInvalidation(t *testing.T) {
	ctx := context.Background()

	// 1. Mic mute server failure must NOT auto-unmute local mic.
	t.Run("mic mute preserved on server failure", func(t *testing.T) {
		vc := &fakeVoiceController{}
		sess := NewSession(vc)
		sess.mu.Lock()
		sess.generation = 1
		sess.updateClientFn = func(context.Context, ts.ClientUpdateOptions) error {
			return errors.New("rpc timeout")
		}
		sess.mu.Unlock()

		if err := sess.SetMuteState(ctx, true, false); err == nil {
			t.Fatalf("expected server error")
		}
		snap := sess.Snapshot()
		if !snap.MicrophoneMuted || !vc.micMuted {
			t.Fatalf("expected local mic mute preserved after server failure, snap=%v voice=%v", snap.MicrophoneMuted, vc.micMuted)
		}
	})

	// 2. AFK failure still rolls back even if speaker mute changed concurrently.
	t.Run("afk rollback independent of speaker toggle", func(t *testing.T) {
		vc := &fakeVoiceController{}
		sess := NewSession(vc)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		callNum := 0
		sess.mu.Lock()
		sess.generation = 1
		sess.updateClientFn = func(context.Context, ts.ClientUpdateOptions) error {
			callNum++
			if callNum == 1 {
				started <- struct{}{}
				<-release
				return errors.New("away rejected")
			}
			return nil
		}
		sess.mu.Unlock()

		afkDone := make(chan error, 1)
		go func() { afkDone <- sess.SetAway(ctx, true, "午休") }()
		<-started

		spkDone := make(chan error, 1)
		go func() { spkDone <- sess.SetMuteState(ctx, false, true) }()
		// Wait until speaker local state has been updated before releasing AFK error.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if sess.Snapshot().SpeakerMuted {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(release)

		if err := <-afkDone; err == nil {
			t.Fatalf("expected SetAway error")
		}
		if err := <-spkDone; err != nil {
			t.Fatalf("unexpected speaker mute error: %v", err)
		}

		snap := sess.Snapshot()
		if snap.Away || snap.AwayMessage != "" {
			t.Fatalf("expected AFK rolled back despite concurrent speaker toggle, got %+v", snap)
		}
		if !snap.SpeakerMuted || !vc.spkMuted {
			t.Fatalf("expected speaker mute preserved, got snap=%v voice=%v", snap.SpeakerMuted, vc.spkMuted)
		}
	})

	// 3. Rapid SetAway(true) + SetAway(false) delivers strictly ordered final state (away=false).
	t.Run("serialized server sync prevents out-of-order away", func(t *testing.T) {
		vc := &fakeVoiceController{}
		sess := NewSession(vc)
		firstStarted := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		var (
			mu   sync.Mutex
			sent []bool
		)
		sess.mu.Lock()
		sess.generation = 1
		sess.updateClientFn = func(_ context.Context, opts ts.ClientUpdateOptions) error {
			mu.Lock()
			idx := len(sent)
			sent = append(sent, opts.IsAway != nil && *opts.IsAway)
			mu.Unlock()
			if idx == 0 {
				firstStarted <- struct{}{}
				<-releaseFirst
			}
			return nil
		}
		sess.mu.Unlock()

		done1 := make(chan error, 1)
		go func() { done1 <- sess.SetAway(ctx, true, "away") }()
		<-firstStarted

		done2 := make(chan error, 1)
		go func() { done2 <- sess.SetAway(ctx, false, "") }()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !sess.Snapshot().Away {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseFirst)

		if err := <-done1; err != nil {
			t.Fatalf("SetAway(true): %v", err)
		}
		if err := <-done2; err != nil {
			t.Fatalf("SetAway(false): %v", err)
		}

		mu.Lock()
		last := sent[len(sent)-1]
		mu.Unlock()
		if last {
			t.Fatalf("expected final server RPC to have IsAway=false, sent=%v", sent)
		}
	})

	// 4. Failing SetAway(false) from before Disconnect must NOT restore old AFK state.
	t.Run("disconnect invalidates in-flight away rollback", func(t *testing.T) {
		vc := &fakeVoiceController{}
		sess := NewSession(vc)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		sess.mu.Lock()
		sess.generation = 1
		sess.away = true
		sess.awayMessage = "old away"
		sess.updateClientFn = func(context.Context, ts.ClientUpdateOptions) error {
			started <- struct{}{}
			<-release
			return errors.New("connection closed")
		}
		sess.mu.Unlock()

		done := make(chan error, 1)
		go func() { done <- sess.SetAway(ctx, false, "") }()
		<-started

		if err := sess.Disconnect(ctx); err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
		close(release)
		if err := <-done; err == nil {
			t.Fatal("expected SetAway error after disconnect")
		}

		snap := sess.Snapshot()
		if snap.Away || snap.AwayMessage != "" {
			t.Fatalf("stale failed SetAway restored old AFK after Disconnect: %+v", snap)
		}
	})

	// 5. Two consecutive failed SetAway updates roll back to the last server-confirmed AFK state,
	// never to the intermediate optimistic false state (which would unmute the mic).
	t.Run("consecutive failed afk updates preserve confirmed away", func(t *testing.T) {
		vc := &fakeVoiceController{}
		sess := NewSession(vc)
		secondStarted := make(chan struct{}, 1)
		releaseSecond := make(chan struct{})
		var (
			mu    sync.Mutex
			calls int
		)
		sess.mu.Lock()
		sess.generation = 1
		sess.updateClientFn = func(context.Context, ts.ClientUpdateOptions) error {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			switch n {
			case 1:
				return nil
			case 2:
				secondStarted <- struct{}{}
				<-releaseSecond
				return errors.New("reject cancel away")
			default:
				return errors.New("reject re-enable away")
			}
		}
		sess.mu.Unlock()

		// Step 1: initial AFK succeeds on server.
		if err := sess.SetAway(ctx, true, "busy"); err != nil {
			t.Fatalf("initial SetAway(true): %v", err)
		}
		if !vc.micMuted {
			t.Fatalf("expected mic muted after confirmed AFK")
		}

		// Step 2: user cancels AFK (in flight, will fail).
		cancelDone := make(chan error, 1)
		go func() { cancelDone <- sess.SetAway(ctx, false, "") }()
		<-secondStarted

		// Step 3: while cancel is in flight, user enables AFK again (will also fail).
		reEnableDone := make(chan error, 1)
		go func() { reEnableDone <- sess.SetAway(ctx, true, "busy") }()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if sess.Snapshot().Away {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseSecond)

		if err := <-cancelDone; err == nil {
			t.Fatalf("expected cancel SetAway error")
		}
		if err := <-reEnableDone; err == nil {
			t.Fatalf("expected re-enable SetAway error")
		}

		snap := sess.Snapshot()
		if !snap.Away || snap.AwayMessage != "busy" {
			t.Fatalf("expected rollback to server-confirmed AFK, got %+v", snap)
		}
		vc.mu.Lock()
		micMuted := vc.micMuted
		vc.mu.Unlock()
		if !micMuted {
			t.Fatalf("expected mic to stay muted after consecutive failed AFK updates")
		}
	})

	// 6. Disconnecting while AFK cancels the session and detaches voice BEFORE lifting AFK mic mute.
	t.Run("disconnect detaches voice before lifting afk mute", func(t *testing.T) {
		vc := &fakeVoiceController{}
		sess := NewSession(vc)
		if err := sess.SetAway(ctx, true, "afk"); err != nil {
			t.Fatalf("SetAway: %v", err)
		}
		sess.mu.Lock()
		sess.sessionCancel = func() { vc.record("cancel") }
		sess.mu.Unlock()
		vc.mu.Lock()
		vc.events = nil
		vc.mu.Unlock()

		if err := sess.Disconnect(ctx); err != nil {
			t.Fatalf("Disconnect: %v", err)
		}

		vc.mu.Lock()
		events := append([]string(nil), vc.events...)
		vc.mu.Unlock()
		cancelIdx, detachIdx, unmuteIdx := -1, -1, -1
		for i, ev := range events {
			switch ev {
			case "cancel":
				cancelIdx = i
			case "detach":
				detachIdx = i
			case "mic:false":
				unmuteIdx = i
			}
		}
		if cancelIdx < 0 || detachIdx < 0 || unmuteIdx < 0 || cancelIdx >= detachIdx || detachIdx >= unmuteIdx {
			t.Fatalf("expected cancel -> detach -> mic:false order on AFK disconnect, got events=%v", events)
		}
	})
}

func TestRetryServerRefusal(t *testing.T) {
	for _, test := range []struct {
		code    errcode.Code
		attempt int
		retry   bool
	}{
		{errcode.ServerInvalidPassword, 1, false},
		{errcode.BanFlooding, 1, false},
		{errcode.ClientVersionOutdated, 1, false},
		{errcode.ParameterInvalid, 2, true},
		{errcode.ParameterInvalid, 3, false},
		{errcode.ClientTooManyClonesConnected, 3, true},
		{errcode.ClientCannotVerifyNow, 3, true},
	} {
		if shouldRetry(&ts.ServerError{Code: test.code}, test.attempt) != test.retry {
			t.Errorf("code=%v attempt=%d: want retry=%t", test.code, test.attempt, test.retry)
		}
	}
}

func TestSessionRepeatedConnectionLoss(t *testing.T) {
	vc := &fakeVoiceController{}
	s := NewSession(vc)
	s.speaking = map[ts.ClientID]bool{5: true}
	s.handleDisconnected(nil, s.generation, tsclient.DisconnectedEvent{WillReconnect: true, Err: errors.New("network lost")})
	s.logs.append(s.generation, "retry 1")
	s.handleDisconnected(nil, s.generation, tsclient.DisconnectedEvent{WillReconnect: true, Err: context.DeadlineExceeded})
	snap := s.Snapshot()
	if !snap.Reconnecting || len(snap.Speaking) != 0 || !slices.Contains(vc.events, "detach") {
		t.Errorf("reconnecting=%t speaking=%v events=%v", snap.Reconnecting, snap.Speaking, vc.events)
	}
	if len(snap.Messages) != 1 || !strings.Contains(snap.Messages[0].Body, "network lost") {
		t.Errorf("expected one interruption: %v", snap.Messages)
	}
	if len(snap.ConnectLogs) == 0 || snap.ConnectLogs[0].Line != "retry 1" {
		t.Errorf("lost previous attempt: %v", snap.ConnectLogs)
	}
	s.handleDisconnected(nil, s.generation, tsclient.DisconnectedEvent{Err: errors.New("banned")})
	if snap := s.Snapshot(); snap.Reconnecting || snap.LastError != "banned" || len(snap.Messages) != 2 {
		t.Fatalf("reconnecting=%t error=%q messages=%d", snap.Reconnecting, snap.LastError, len(snap.Messages))
	}
}

func TestSessionAwayEditInterruptedByReconnect(t *testing.T) {
	for _, result := range []struct {
		name string
		err  error
	}{
		{"late failure", ts.ErrNotConnected},
		{"late success", nil},
	} {
		t.Run(result.name, func(t *testing.T) {
			vc := &fakeVoiceController{}
			sess := NewSession(vc)
			sess.updateClientFn = func(_ context.Context, opts ts.ClientUpdateOptions) error {
				if *opts.AwayMessage == "meeting" {
					sess.handleDisconnected(nil, sess.generation, tsclient.DisconnectedEvent{WillReconnect: true})
					return result.err
				}
				return nil
			}
			if err := sess.SetAway(t.Context(), true, "lunch"); err != nil {
				t.Fatal(err)
			}
			_ = sess.SetAway(t.Context(), true, "meeting")
			snap := sess.Snapshot()
			if !snap.Reconnecting || !snap.Away || snap.AwayMessage != "meeting" || !vc.micMuted {
				t.Fatalf("lost local AFK during reconnect: %+v, micMuted=%v", snap, vc.micMuted)
			}
			if sess.confirmedAway || sess.confirmedAwayMessage != "" || sess.syncedStateSeq != 0 {
				t.Fatal("old connection confirmed state for the next connection")
			}
		})
	}
}

func TestSessionSpeakerChangeDuringDetachKeepsMicMuted(t *testing.T) {
	vc := &fakeVoiceController{}
	sess := NewSession(vc)
	if err := sess.SetAway(t.Context(), true, "lunch"); err != nil {
		t.Fatal(err)
	}
	if err := sess.SetMuteState(t.Context(), false, true); err != nil {
		t.Fatal(err)
	}
	vc.onDetach = func() {
		if err := sess.SetMuteState(t.Context(), false, false); err != nil {
			t.Fatal(err)
		}
		if !vc.micMuted {
			t.Error("speaker change unmuted the mic before detach completed")
		}
	}
	if err := sess.Disconnect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if vc.micMuted || vc.spkMuted {
		t.Fatalf("after detach: micMuted=%v speakerMuted=%v", vc.micMuted, vc.spkMuted)
	}
}

func TestSessionSpeakerMuteFollowsManualMicIntent(t *testing.T) {
	vc := &fakeVoiceController{}
	sess := NewSession(vc)
	var sent ts.ClientUpdateOptions
	sess.updateClientFn = func(_ context.Context, opts ts.ClientUpdateOptions) error {
		sent = opts
		return nil
	}
	check := func(err error, mic, speaker bool) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if sent.IsInputMuted == nil || sent.IsOutputMuted == nil {
			t.Fatal("missing server mute update")
		}
		if vc.micMuted != mic || vc.spkMuted != speaker || *sent.IsInputMuted != mic || *sent.IsOutputMuted != speaker {
			t.Fatalf("local mute (%v, %v), server mute (%v, %v), want (%v, %v)", vc.micMuted, vc.spkMuted, *sent.IsInputMuted, *sent.IsOutputMuted, mic, speaker)
		}
		sent = ts.ClientUpdateOptions{}
	}
	ctx := t.Context()
	check(sess.SetMuteState(ctx, false, true), true, true)
	check(sess.SetMuteState(ctx, false, false), false, false)
	check(sess.SetMuteState(ctx, true, true), true, true)
	check(sess.SetMuteState(ctx, true, false), true, false)
}

func TestSessionAwayStateAndEffectiveMicMute(t *testing.T) {
	vc := &fakeVoiceController{}
	sess := NewSession(vc)
	ctx := context.Background()

	// Going away with a message updates snapshot and mutes local voice transmission.
	if err := sess.SetAway(ctx, true, "  吃饭中  "); err != nil {
		t.Fatalf("SetAway(true): %v", err)
	}
	snap := sess.Snapshot()
	if !snap.Away || snap.AwayMessage != "吃饭中" {
		t.Fatalf("expected Away=true AwayMessage=吃饭中, got %+v", snap)
	}
	if !vc.micMuted {
		t.Fatalf("expected effective mic muted while away")
	}

	// Unmuting mic button while still away keeps local transmission muted.
	if err := sess.SetMuteState(ctx, false, false); err != nil {
		t.Fatalf("unmute mic: %v", err)
	}
	if !vc.micMuted {
		t.Fatalf("expected mic transmission to remain muted while away")
	}

	// Leaving away clears away message and restores unmuted mic transmission.
	if err := sess.SetAway(ctx, false, "ignored"); err != nil {
		t.Fatalf("SetAway(false): %v", err)
	}
	snap = sess.Snapshot()
	if snap.Away || snap.AwayMessage != "" {
		t.Fatalf("expected Away=false and empty AwayMessage, got %+v", snap)
	}
	if vc.micMuted {
		t.Fatalf("expected mic transmission restored after leaving away")
	}

	// When mic was explicitly muted, leaving away must keep mic muted.
	if err := sess.SetMuteState(ctx, true, false); err != nil {
		t.Fatalf("mute mic: %v", err)
	}
	if err := sess.SetAway(ctx, true, "马上回来"); err != nil {
		t.Fatalf("SetAway(true): %v", err)
	}
	if err := sess.SetAway(ctx, false, ""); err != nil {
		t.Fatalf("SetAway(false): %v", err)
	}
	if !vc.micMuted {
		t.Fatalf("expected explicit mic mute preserved after leaving away")
	}
}
