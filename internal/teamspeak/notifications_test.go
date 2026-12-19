package teamspeak

import (
	"context"
	"testing"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
)

func TestNotificationHistoryDoesNotOverwritePublishedSnapshots(t *testing.T) {
	s := NewSession(nil)
	s.addNotificationLocked(Notification{Kind: "lost"})
	first := s.snapshotLocked()
	for range 64 {
		s.addNotificationLocked(Notification{Kind: "sent"})
	}
	if len(first.Notifications) != 1 || first.Notifications[0].Kind != "lost" || s.notifications[0].ID <= first.Notifications[0].ID {
		t.Fatal("trimming notifications overwrote a published snapshot or retained stale events")
	}
}

func TestNotificationReasons(t *testing.T) {
	for _, tc := range []struct {
		reason        ts.Reason
		enter, server bool
		want          string
	}{
		{ts.ReasonSubscription, true, true, ""}, {ts.ReasonSubscription, false, false, ""},
		{ts.ReasonNone, true, true, "member_connected"}, {ts.ReasonNone, true, false, "user_join"},
		{ts.ReasonNone, false, false, "user_leave"}, {ts.ReasonDisconnect, false, true, "member_disconnected"},
		{ts.ReasonLostConnection, false, true, "member_lost"},
		{ts.ReasonMoved, true, false, "moved_in"}, {ts.ReasonMoved, false, false, "moved_out"},
		{ts.ReasonKickChannel, true, false, "kicked_in"}, {ts.ReasonKickChannel, false, false, "member_kick_channel"},
		{ts.ReasonKickServer, false, true, "member_kick_server"}, {ts.ReasonKickServerBan, false, true, "member_ban"},
	} {
		if got := memberNotice(tc.reason, tc.enter, tc.server); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
	for err, want := range map[error]string{nil: "disconnect", context.DeadlineExceeded: "lost", &tsclient.RemovedError{Reason: ts.ReasonKickServer}: "self_kick_server", &tsclient.RemovedError{Reason: ts.ReasonKickServerBan}: "self_ban"} {
		if got := disconnectNotice(err); got != want {
			t.Errorf("disconnect %v: got %q, want %q", err, got, want)
		}
	}
}
