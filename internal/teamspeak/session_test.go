package teamspeak

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	ts "github.com/honeybbq/teamspeak-go"

	"teamspeak-client/internal/storage"
)

func TestSessionValidationAndErrorsAreEnglishOrRawSDK(t *testing.T) {
	sess := NewSession(storage.NewIdentityStore(t.TempDir()), nil)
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

func TestSessionReportsConnectingImmediatelyAndCapturesDebugLogs(t *testing.T) {
	sess := NewSession(storage.NewIdentityStore(t.TempDir()), nil)

	var (
		mu            sync.Mutex
		sawConnecting bool
		sawDebugLog   bool
		sawBadDisconn bool
		logArrivedCh  = make(chan struct{}, 1)
	)
	unsub := sess.OnChange(func(snap ServerSnapshot) {
		mu.Lock()
		defer mu.Unlock()
		if snap.Status == ts.StatusConnecting {
			sawConnecting = true
		}
		if snap.Status == ts.StatusDisconnected && len(snap.ConnectLogs) > 0 && snap.LastError == "" {
			sawBadDisconn = true
		}
		if len(snap.ConnectLogs) > 0 && !sawDebugLog {
			sawDebugLog = true
			select {
			case logArrivedCh <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		// Unused local UDP port triggers immediate resolve + handshake packets & debug logs.
		done <- sess.Connect(ctx, ConnectParams{
			Address:  "127.0.0.1:19987",
			Nickname: "Alice",
		})
	}()

	select {
	case <-logArrivedCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("expected teamspeak-go debug logs during Connect")
	}

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if !sawConnecting {
		t.Fatalf("expected StatusConnecting snapshot during Connect")
	}
	if sawBadDisconn {
		t.Fatalf("saw unexpected StatusDisconnected while connect logs were streaming")
	}
	if snap := sess.Snapshot(); snap.Status != ts.StatusDisconnected {
		t.Fatalf("expected StatusDisconnected after cancel, got %v", snap.Status)
	}
}
