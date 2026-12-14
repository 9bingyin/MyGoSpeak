package myteamspeak

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"testing/synctest"

	"teamspeak-client/internal/storage"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBookmarkSyncPreservesUnknownFieldsAndRejectsConflict(t *testing.T) {
	a, err := (&Account{session: "session", owner: "test", Email: "test@example.org"}).unlock(bytes.Repeat([]byte{42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	data := message{}.text(1, "Old").text(2, "example.org").text(8, "Lobby").number(10, 42).text(13, "hotkey profile").number(22, 0)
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
			if fields := item.get(16); fields.str(1) != "New" || fields.num(10) != 42 || fields.str(13) != "hotkey profile" || fields.num(22) != 1 {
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
	if !next.Bookmarks[0].DisableMyTeamSpeak {
		t.Fatal("ignored myTeamSpeak opt-out")
	}
	next.Bookmarks[0].DisableMyTeamSpeak = false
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
	if err := store.SavePending(a.owner, []byte{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Restore(store); err == nil {
		t.Fatal("accepted a truncated pending file")
	}
	next.Bookmarks[0].Name = "Conflicting edit"
	if _, err := a.Save(ctx, base, next); err == nil || uploads != 1 {
		t.Fatal("overwrote a newer remote edit")
	}
}

func TestPullDisplayedBadgesAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, err := (&Account{session: "test"}).unlock(bytes.Repeat([]byte{42}, 32))
		if err != nil {
			t.Fatal(err)
		}
		original := client.Transport
		t.Cleanup(func() { client.Transport = original })
		attempts := 0
		client.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 || req.URL.Path != "/synchronization" {
				return nil, os.ErrDeadlineExceeded
			}
			data, err := io.ReadAll(req.Body)
			if err != nil || !bytes.Contains(data, message{}.number(1, 5).text(2, emptyVersion)) {
				t.Fatal("missing CONFIG request")
			}
			chat := message{}.text(1, "chat-2.tmspk.net").text(2, "alice").text(3, "private")
			prefs := message{}.text(2, "dragon").number(3, 1).text(4, "private").add(5, chat)
			item := message{}.text(2, "config").add(21, prefs)
			entry := message{}.text(1, "config").add(3, a.seal(item))
			reply := message{}.number(1, 301).add(2, message{}.number(1, 5).add(3, entry))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
		})
		snap, err := a.Pull(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if snap.DisplayedBadges != "dragon" || snap.ChatUserID != "@alice:chat-2.tmspk.net" || len(snap.Items) != 0 {
			t.Fatal("unexpected badge selection or stored CONFIG")
		}
		if err := a.RedeemBadge(t.Context(), "test"); err != os.ErrDeadlineExceeded || !IsUnavailable(t.Context(), err) || attempts != 3 {
			t.Fatalf("redeem: %v, total requests: %d", err, attempts)
		}
	})
}

func TestBadgeRedemptionChecksSessionBeforeLogout(t *testing.T) {
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	const email = "test@example.invalid"
	proof := bytes.Repeat([]byte{42}, 48)
	for _, tc := range []struct {
		name               string
		auth               uint64
		redeemError, renew bool
		want               error
	}{
		{"refresh", 102, false, false, nil},
		{"expired with saved credential", 103, false, true, nil},
		{"expired", 103, false, false, ErrSessionExpired},
		{"unavailable", 104, false, false, ErrUnavailable},
		{"ambiguous redemption", 102, true, false, ErrBadgeUnconfirmed},
		{"expired redemption", 103, true, false, ErrSessionExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := message{}.text(1, "test").text(2, "owner").add(3, make([]byte, 32)).text(4, email)
			if tc.renew {
				data = data.add(10, proof)
			}
			user, err := Resume(data)
			if err != nil {
				t.Fatal(err)
			}
			var writes, reads, checks, logins int
			client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				end := 1 + int(raw[0])
				req := message(raw[end:])
				var reply message
				switch string(raw[1:end]) {
				case "redeemBadgeCode":
					writes++
					if req.str(1) != "Auto Assign" || req.str(2) != "test" {
						t.Fatal("incorrect redemption request")
					}
					reply = message{}.number(1, 1).text(4, "new")
					if tc.redeemError {
						reply = message{}.number(3, 109)
					}
				case "getBadges":
					reads++
					reply = message{}.number(2, 109)
					if reads == 2 && (!tc.renew || req.str(1) == "renewed") {
						reply = message{}.add(1, message{}.text(1, "new"))
					}
				case "session":
					if r.URL.Path != "/authentication" || req.str(1) != "test" {
						t.Fatal("wrong session check")
					}
					checks++
					reply = message{}.number(1, tc.auth)
				case "login":
					logins++
					if !tc.renew || logins != 1 || req.str(1) != email || req.str(2) != base64.StdEncoding.EncodeToString(proof) {
						t.Fatal("unexpected login")
					}
					reply = reply.number(5, 200).text(2, "renewed").text(4, "owner")
				default:
					t.Fatal("unexpected request")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
			})
			err = user.RedeemBadge(t.Context(), "Auto Assign")
			var ids []string
			if err == nil {
				ids, err = user.BadgeIDs(t.Context())
			}
			if writes != 1 || checks != 1 || err != tc.want {
				t.Fatalf("writes=%d checks=%d: got %v, want %v", writes, checks, err, tc.want)
			}
			if tc.renew {
				resumed, err := Resume(user.SessionData())
				if err != nil || resumed.session != "renewed" || !bytes.Equal(resumed.itemKey, user.itemKey) {
					t.Fatal("renewed session or account key lost")
				}
			}
			if err == nil && (len(ids) != 1 || ids[0] != "new") {
				t.Fatal("missing redeemed badge after refresh")
			}
		})
	}
}

func TestCachedSyncReplacesOnlyReturnedClasses(t *testing.T) {
	a, err := (&Account{session: "mock", owner: "alice"}).unlock(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	store := storage.NewProfileStore(t.TempDir(), nil)
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	bookmark := message{}.text(2, "one").add(16, message{}.text(2, "voice.example").text(7, "private").number(22, 0)).text(7, "folder")
	folder := message{}.text(2, "folder").add(22, message{}.text(1, "Group"))
	reply := message{}.number(1, 301).text(3, "global").add(2, message{}.text(2, "bm").add(3, message{}.text(1, "one").add(3, a.seal(bookmark))))
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		req := message(raw[1+int(raw[0]):])
		if reply.str(3) == "updated" && (req.str(3) != "global" || req.all(2)[0].str(2) != "bm") {
			t.Fatal("missing cached versions")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
	})
	snap, err := a.Pull(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Cache(store, snap); err != nil {
		t.Fatal(err)
	}
	raw, err := store.LoadCache(a.owner)
	if err != nil || len(raw) == 0 || bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("voice.example")) {
		t.Fatal("missing or unencrypted cache")
	}
	other, _ := (&Account{owner: "bob"}).unlock(make([]byte, 32))
	if err := store.SaveCache(other.owner, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Cached(store); err == nil {
		t.Fatal("accepted another account's cache")
	}
	cached, err := a.Cached(store)
	if err != nil {
		t.Fatal(err)
	}
	reply = message{}.number(1, 300).text(3, "global")
	if same, err := a.Refresh(t.Context(), cached); err != nil || same != cached {
		t.Fatal("unchanged reply discarded cache")
	}
	reply = message{}.number(1, 301).text(3, "updated").add(2, message{}.number(1, folders).text(2, "f").add(3, message{}.text(1, "folder").add(3, a.seal(folder))))
	updated, err := a.Refresh(t.Context(), cached)
	if err != nil {
		t.Fatal(err)
	}
	if b := updated.Bookmarks; len(b) != 1 || b[0].Folder != "Group" || !b[0].DisableMyTeamSpeak || b[0].ServerPassword != "private" {
		t.Fatal("partial response lost bookmark data")
	}
	reply = message{}.number(1, 301).add(2, message{}.number(1, bookmarks).text(2, "empty"))
	empty, err := a.Refresh(t.Context(), updated)
	if err != nil || len(empty.Bookmarks) != 0 || len(updated.Bookmarks) != 1 || empty.Items["one"] != nil {
		t.Fatal("explicit empty class did not replace previous contents")
	}
}

func TestBadgeSyncPreservesPrivateConfig(t *testing.T) {
	a, err := (&Account{session: "s"}).unlock(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	prefs := message{}.text(2, "a").number(3, 1).text(4, "token").add(5, message{}.text(3, "secret")).number(80, 7)
	remote := message{}.text(2, "cfg").text(3, "v1").add(21, prefs)
	old := client.Transport
	t.Cleanup(func() { client.Transport = old })
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var reply message
		if string(raw[1:1+raw[0]]) == "requestServerItems" {
			req := message(raw[1+raw[0]:])
			if req.all(2)[2].str(2) != emptyVersion {
				t.Fatal("CONFIG must be fetched before patching")
			}
			if remote.str(3) != "v1" && req.all(2)[0].str(2) != "bm" {
				t.Fatal("badge edits discarded unrelated sync versions")
			}
		}
		if string(raw[1:1+raw[0]]) == "synchronizeItems" {
			req := message(raw[1+raw[0]:])
			class := req.get(2)
			item, err := a.open(class.get(3).get(3))
			if err != nil {
				return nil, err
			}
			if class.num(1) != config || item.str(2) != "cfg" || item.str(5) != remote.str(3) {
				t.Fatal("wrong CONFIG revision")
			}
			remote = item
			reply = message{}.number(1, 300)
		} else {
			reply = message{}.number(1, 301).text(3, "g").add(2, message{}.text(2, "bm")).add(2, message{}.number(1, config).text(2, remote.str(3)).add(3, message{}.text(1, "cfg").add(3, a.seal(remote))))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
	})
	base, err := a.Pull(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	save := func(ids string) error {
		next := base.Profile
		next.DisplayedBadges = ids
		updated, err := a.Save(t.Context(), base, next)
		if err == nil {
			base = updated
		}
		return err
	}
	if err := save("a,b,c,d"); err == nil {
		t.Fatal("accepted four badges")
	}
	if err := save("b,a"); err != nil {
		t.Fatal(err)
	}
	if fields := remote.get(21); fields.num(3) != 1 || len(fields.all(2)) != 2 || string(fields.all(2)[0]) != "b" || string(fields.all(2)[1]) != "a" {
		t.Fatal("wrong display order")
	}
	if err := save(""); err != nil {
		t.Fatal(err)
	}
	if fields := remote.get(21); fields.num(3) != 0 || len(fields.all(2)) != 0 || fields.str(4) != "token" || fields.get(5).str(3) != "secret" || fields.num(80) != 7 {
		t.Fatal("incorrect CONFIG patch")
	}
	remote = remote.patch(message{}.add(21, prefs))
	if err := save("b"); err == nil {
		t.Fatal("overwrote another device's selection")
	}
}

func TestVoiceProfileOnlyPublishesWornBadges(t *testing.T) {
	signature := bytes.Repeat([]byte{42}, 64)
	avatar := message{}.add(1, message{}.text(1, "avatar")).number(2, 1).add(3, signature)
	account := Account{owner: "test", session: "secret", itemKey: make([]byte, 32), certificate: message("cert"), signedAvatar: avatar}
	user, err := Resume(account.SessionData())
	if err != nil {
		t.Fatal(err)
	}
	if user.HasVoiceIdentity() {
		t.Fatal("legacy login cannot authenticate to a voice server")
	}
	badge := func(id string) message { return message{}.add(1, message{}.text(1, id)).add(2, signature).number(3, 1) }
	owned := message{}.add(1, badge("first")).add(1, badge("hidden")).add(1, badge("last"))
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	client.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		data, err := io.ReadAll(req.Body)
		const method = "getSignedBadges"
		if err != nil || !bytes.HasPrefix(data, append([]byte{byte(len(method))}, method...)) {
			t.Fatalf("unexpected badge request: %v", err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(message{}.add(1, owned)))}, nil
	})
	profile, err := user.VoiceProfile(t.Context(), "last,first")
	want := message{}.add(1, badge("last")).add(1, badge("first"))
	if err != nil || string(profile.Certificate) != "cert" || !bytes.Equal(profile.Avatar, avatar) || !bytes.Equal(profile.Badges, want) {
		t.Fatalf("wrong voice profile: %v", err)
	}
	if partial, err := user.VoiceProfile(t.Context(), "missing"); err == nil || partial.Badges != nil || !bytes.Equal(partial.Avatar, avatar) || string(partial.Certificate) != "cert" {
		t.Fatal("missing badge must not discard the signed avatar or send unsigned badges")
	}
}

func TestVoiceIdentitySurvivesResume(t *testing.T) {
	a, err := (&Account{owner: "fixture", session: "test"}).unlock(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	id := append([]byte{1, 32}, make([]byte, 31)...)
	pub := bytes.Repeat([]byte{0x66}, 32)
	pub[0] = 0x58
	key := append(message{1}, make([]byte, 31)...)
	a.voiceData = message{}.add(1, pub).add(2, message{}.add(1, a.seal(key))).number(3, 1790376353).add(4, id).add(5, bytes.Repeat([]byte{42}, 176))
	user, err := Resume(a.SessionData())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := user.voiceIdentity()
		if err != nil || !bytes.Equal(got.PrivateKey, key) || got.CreationTime != 11671560475690139648 || !user.HasVoiceIdentity() || !bytes.Equal(got.ID, id) {
			t.Fatalf("wrong voice identity after restore: %v", err)
		}
		clear(got.PrivateKey)
	}
	user.voiceData.get(2).get(1)[20] ^= 1
	if _, err := user.voiceIdentity(); err == nil {
		t.Fatal("accepted corrupt encrypted account key")
	}
}

func TestSignedUserTag(t *testing.T) {
	const matrix = "@alice:chat-2.tmspk.net"
	const tag = "Alice@myteamspeak.com"
	a := Account{session: "private-session"}
	token := message{}.add(1, make([]byte, 64)).text(2, "cert").number(3, 123).add(4, message{}.text(1, tag))
	primary := tag
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	client.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil || req.URL.Path != "/tschat" || !bytes.Equal(raw[1+int(raw[0]):], message{}.text(1, a.session).text(2, matrix)) {
			t.Fatal("invalid chat request")
		}
		var reply message
		switch string(raw[1 : 1+int(raw[0])]) {
		case "getActiveIdentifierList":
			reply = reply.add(1, message{}.text(1, primary).text(2, matrix).number(3, 1)).add(2, message{}.number(1, 1))
		case "requestSignedAllowedIdentifierList":
			reply = reply.add(1, token)
		default:
			t.Fatal("unexpected method")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
	})
	data, err := a.UserTag(t.Context(), matrix)
	var got struct {
		Tag     string
		Token   string `json:"myts_token"`
		Updated int64
	}
	if err != nil || json.Unmarshal([]byte(data), &got) != nil || got.Tag != tag || got.Token != base64.StdEncoding.EncodeToString(token) || got.Updated <= 0 {
		t.Fatalf("invalid public user tag: %v", err)
	}
	primary = "Other"
	if value, err := a.UserTag(t.Context(), matrix); err == nil || value != "" {
		t.Fatal("published a tag missing from the signed list")
	}
}

func TestFileRequestPreservesCauseWithoutSignature(t *testing.T) {
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	const signed = "https://example.org/?signature=private"
	dns := &net.DNSError{IsNotFound: true, Name: "example.org"}
	client.Transport = testTransport(func(*http.Request) (*http.Response, error) { return nil, dns })
	if _, err := sendFileRequest(t.Context(), http.MethodGet, signed, nil); err != dns || IsUnavailable(t.Context(), err) {
		t.Errorf("expected original permanent DNS error without retry, got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.Transport = testTransport(func(*http.Request) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	})
	_, err := sendFileRequest(ctx, http.MethodGet, signed, nil)
	if err != context.Canceled {
		t.Fatalf("expected raw cancellation, got %v", err)
	}
}

func TestChatFileTransfer(t *testing.T) {
	original := client.Transport
	t.Cleanup(func() { client.Transport = original })
	const user = "@alice===:chat-2.tmspk.net"
	const serverUID = "q80="
	var uploaded []byte
	client.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
		var data []byte
		if req.Method != http.MethodPost && req.Header.Get("Content-Type") != "text/plain" {
			t.Fatal("incorrect signed content type")
		}
		switch req.Method {
		case http.MethodPost:
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			end := int(raw[0]) + 1
			fields := message(raw[end:])
			if fields.str(1) != "session" || fields.str(2) != "alice===" || fields.str(3) != "ABCD" {
				t.Fatal("wrong session, sender or server UID")
			}
			method := string(raw[1:end])
			if method == "requestDownloadFile" && fields.str(4) != "file" {
				t.Fatal("missing file id")
			}
			data = message{}.number(1, 1).text(5, "file").text(6, "https://storage.googleapis.com/test?signature=private")
		case http.MethodPut:
			uploaded, _ = io.ReadAll(req.Body)
		case http.MethodGet:
			data = uploaded
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	a := &Account{session: "session"}
	file, err := a.UploadImage(t.Context(), serverUID, user, "a.png", []byte("test"))
	if err != nil || !file.V2 || file.User != user || file.Type != "ts.file.myts" || file.Body != "a.png" || file.Size != 4 {
		t.Fatalf("upload: %+v %v", file, err)
	}
	data, err := a.DownloadImage(t.Context(), serverUID, file)
	if err != nil || string(data) != "test" {
		t.Fatalf("download: %q %v", data, err)
	}
	file.Size--
	if _, err := a.DownloadImage(t.Context(), serverUID, file); err == nil {
		t.Fatal("accepted oversized image")
	}
}
