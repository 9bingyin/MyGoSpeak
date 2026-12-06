package teamspeak

import (
	"context"
	"errors"
	"testing"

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
