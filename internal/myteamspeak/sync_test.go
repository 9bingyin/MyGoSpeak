package myteamspeak

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"teamspeak-client/internal/storage"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBookmarkSyncPreservesUnknownFieldsAndRejectsConflict(t *testing.T) {
	a, err := (&Account{session: "session", owner: "test", Email: "test@example.org"}).unlock(bytes.Repeat([]byte{42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	data := message{}.text(1, "Old").text(2, "example.org").text(8, "Lobby").number(10, 42).text(13, "hotkey profile")
	remote := message{}.text(2, "bookmark").text(3, "first").add(16, data)
	uploads := 0
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	client.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		end := 1 + int(raw[0])
		request := message(raw[end:])
		if request.str(1) != a.session {
			t.Fatal("missing session")
		}
		var reply message
		switch string(raw[1:end]) {
		case "requestServerItems":
			entry := message{}.text(1, "bookmark").add(3, a.seal(remote))
			reply = message{}.number(1, 301).add(2, message{}.add(3, entry)).text(3, "cursor")
		case "synchronizeItems":
			uploads++
			entry := request.get(2).get(3)
			item, err := a.open(entry.get(3))
			if err != nil {
				return nil, err
			}
			if request.str(3) != "cursor" || item.str(3) == "" || item.str(3) != entry.str(2) || item.str(5) != "first" {
				t.Fatal("inconsistent revision")
			}
			if fields := item.get(16); fields.str(1) != "New" || fields.num(10) != 42 || fields.str(13) != "hotkey profile" {
				t.Fatal("incorrect bookmark patch")
			}
			remote = item
			reply = message{}.number(1, 300)
		default:
			t.Fatal("unexpected method")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
	})
	ctx := t.Context()
	base, err := a.Pull(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := base.Profile.Clone()
	next.Bookmarks[0].Name = "New"
	store := storage.NewProfileStore(t.TempDir(), nil)
	if err := a.Stage(store, base, next); err != nil {
		t.Fatal(err)
	}
	resumed, err := Resume(a.SessionData())
	if err != nil || resumed.Email != a.Email || resumed.owner != a.owner {
		t.Fatalf("resume account: %v", err)
	}
	restored, edits, err := resumed.Restore(store)
	if err != nil || !edits.Equal(next) {
		t.Fatalf("restore pending: %v", err)
	}
	if _, err := resumed.Save(ctx, restored, edits); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Save(ctx, base, next); err != nil || uploads != 1 {
		t.Fatalf("retry after acknowledged save: %v, uploads %d", err, uploads)
	}
	next.Bookmarks[0].Name = "Conflicting edit"
	if _, err := a.Save(ctx, base, next); err == nil || uploads != 1 {
		t.Fatal("overwrote a newer remote edit")
	}
}
