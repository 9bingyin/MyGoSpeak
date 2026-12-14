package myteamspeak

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"teamspeak-client/internal/storage"
	"teamspeak-client/locales"
)

const (
	bookmarks    = 0
	identities   = 1
	config       = 5
	folders      = 6
	emptyVersion = "00000000-0000-0000-0000-000000000000"
)

var ErrSessionExpired = locales.NewError(locales.SessionExpired)

// Snapshot retains the base for optimistic edits, including fields this client doesn't expose.
type Snapshot struct {
	storage.Profile `json:"Profile"`
	Items           map[string]message
	ChatUserID      string
	Global          string
	Versions        [folders + 1]string
}

func (a *Account) exchange(ctx context.Context, method, version string, classes ...message) (message, error) {
	send := func(session string) (message, error) {
		req := message{}.text(1, session)
		for _, class := range classes {
			req = req.add(2, class)
		}
		return call(ctx, "synchronization", method, req.text(3, version).number(4, 1))
	}
	session := a.sessionID()
	reply, err := send(session)
	if err == nil && reply.num(1) == 102 {
		if err := a.renew(ctx, session); err != nil {
			return nil, err
		}
		reply, err = send(a.sessionID())
	}
	if err != nil {
		return nil, err
	}
	switch code := reply.num(1); code {
	case 300, 301, 302:
		return reply, nil
	case 102:
		return nil, ErrSessionExpired
	default:
		return nil, errors.New(locales.SyncCode(int(code)))
	}
}

func (a *Account) Pull(ctx context.Context) (*Snapshot, error) {
	return a.pull(ctx, nil, nil)
}

func (a *Account) Refresh(ctx context.Context, base *Snapshot) (*Snapshot, error) {
	return a.pull(ctx, base, nil)
}

func (a *Account) pull(ctx context.Context, base *Snapshot, rawConfig *message) (*Snapshot, error) {
	if base == nil {
		base = &Snapshot{}
	}
	kinds := [...]uint64{bookmarks, identities, config, folders}
	var request []message
	for _, class := range kinds {
		request = append(request, message{}.number(1, class).text(2, cmp.Or(base.Versions[class], emptyVersion)))
	}
	reply, err := a.exchange(ctx, "requestServerItems", cmp.Or(base.Global, emptyVersion), request...)
	if err != nil {
		return nil, err
	}
	classes := reply.all(2)
	if len(classes) == 0 && reply.num(1) == 300 && base.Global != "" && (reply.str(3) == "" || reply.str(3) == base.Global) {
		return base, nil
	}
	snap := &Snapshot{Global: cmp.Or(reply.str(3), base.Global), Items: make(map[string]message)}
	// A returned class replaces that entire class. Missing classes with a known version are unchanged.
	var received [folders + 1]bool
	var order []string
	for _, class := range classes {
		kind := class.num(1)
		if !class.valid() {
			return nil, errors.New(locales.BadSyncList())
		}
		if !slices.Contains(kinds[:], kind) {
			continue
		}
		if received[kind] {
			return nil, errors.New(locales.DuplicateSyncList())
		}
		received[kind] = true
		if class.num(4) != 0 {
			continue
		}
		snap.Versions[kind] = class.str(2)
		for _, entry := range class.all(3) {
			if !entry.valid() {
				return nil, errors.New(locales.BadItem())
			}
			if entry.num(4) != 0 {
				continue
			}
			item, err := a.open(entry.get(3))
			if err != nil {
				return nil, err
			}
			id := entry.str(1)
			content := item.get(protowire.Number(16 + kind))
			if item.num(4) == 2 {
				continue
			}
			if id == "" || item.str(2) != id || content == nil || !content.valid() || snap.Items[id] != nil {
				return nil, errors.New(locales.InvalidItem())
			}
			if kind == config {
				if rawConfig != nil {
					if *rawConfig != nil {
						return nil, errors.New(locales.MultipleConfigs())
					}
					*rawConfig = item
				}
				if chat := content.get(5); chat.valid() && chat.str(1) != "" && chat.str(2) != "" {
					name := strings.TrimPrefix(chat.str(2), "@")
					if !strings.Contains(name, ":") {
						name += ":" + chat.str(1)
					}
					snap.ChatUserID = "@" + name
				}
				if content.num(3) != 0 {
					var ids []string
					for _, id := range content.all(2) {
						ids = append(ids, string(id))
					}
					snap.DisplayedBadges = strings.ToLower(strings.Join(ids, ","))
				}
				continue
			}
			snap.Items[id] = item
			if kind == bookmarks {
				order = append(order, id)
			}
			if kind == identities {
				key, err := storage.ParseKey(content.str(1))
				if err != nil {
					return nil, err
				}
				snap.Profile.Identities = append(snap.Profile.Identities, storage.Identity{ID: id, Key: key.Export(), Name: content.str(2), Nickname: content.str(3), Default: content.num(5) != 0})
			}
		}
	}
	for _, kind := range kinds {
		if received[kind] || base.Versions[kind] == "" || base.Versions[kind] == emptyVersion || reply.num(1) == 302 {
			continue
		}
		snap.Versions[kind] = base.Versions[kind]
		switch kind {
		case config:
			snap.DisplayedBadges, snap.ChatUserID = base.DisplayedBadges, base.ChatUserID
			continue
		case identities:
			snap.Identities = base.Identities
		case bookmarks:
			for _, bm := range base.Bookmarks {
				order = append(order, bm.ID)
			}
		}
		for id, item := range base.Items {
			if item.get(protowire.Number(16+kind)) != nil {
				if snap.Items[id] != nil {
					return nil, errors.New(locales.DuplicateItem())
				}
				snap.Items[id] = item
			}
		}
	}
	for _, id := range order {
		item := snap.Items[id]
		data := item.get(16)
		if data == nil {
			continue
		}
		address := data.str(2)
		if port := data.num(3); port != 0 && port != 9987 {
			address = net.JoinHostPort(strings.Trim(address, "[]"), strconv.FormatUint(port, 10))
		}
		ref := data.str(6)
		if _, ok := snap.Profile.Identity(ref); !ok {
			for _, identity := range snap.Profile.Identities {
				if identity.Name == ref {
					ref = identity.ID
					break
				}
			}
		}
		ch := data.str(8)
		if ch == "" && data.num(10) != 0 {
			ch = "/" + strconv.FormatUint(data.num(10), 10)
		}
		bm := storage.Bookmark{ID: id, Name: data.str(1), Address: address, Nickname: data.str(4), IdentityID: ref, ServerPassword: data.str(7), DefaultChannel: ch, ChannelPassword: data.str(9), DisableMyTeamSpeak: data.numOr(22, 1) == 0}
		var path []string
		for parent := item.str(7); parent != "" && parent != emptyVersion; {
			folder := snap.Items[parent]
			if folder == nil || folder.get(22) == nil {
				break
			}
			if len(path) > len(snap.Items) {
				return nil, errors.New(locales.CyclicFolders())
			}
			path = append(path, folder.get(22).str(1))
			parent = folder.str(7)
		}
		slices.Reverse(path)
		bm.Folder = strings.Join(path, " / ")
		snap.Profile.Bookmarks = append(snap.Profile.Bookmarks, bm)
	}
	return snap, nil
}

func bookmarkFields(b, old storage.Bookmark) (message, error) {
	address, port := b.Address, uint64(9987)
	if host, p, err := net.SplitHostPort(address); err == nil {
		address = host
		port, err = strconv.ParseUint(p, 10, 16)
		if err != nil || port == 0 {
			return nil, errors.New(locales.InvalidPort())
		}
	}
	ch := b.DefaultChannel
	var channelID uint64
	if strings.HasPrefix(ch, "/") {
		if n, err := strconv.ParseUint(ch[1:], 10, 64); err == nil {
			channelID = n
			ch = ""
		}
	}
	var fields message
	if old.ID == "" || b.Name != old.Name {
		fields = fields.text(1, b.Name)
	}
	if old.ID == "" || b.Address != old.Address {
		fields = fields.text(2, address).number(3, port)
	}
	if b.Nickname != old.Nickname {
		fields = fields.text(4, b.Nickname)
	}
	if b.IdentityID != old.IdentityID {
		fields = fields.text(6, b.IdentityID)
	}
	if b.ServerPassword != old.ServerPassword {
		fields = fields.text(7, b.ServerPassword)
	}
	if b.DefaultChannel != old.DefaultChannel {
		fields = fields.text(8, ch).number(10, channelID)
	}
	if b.ChannelPassword != old.ChannelPassword {
		fields = fields.text(9, b.ChannelPassword)
	}
	if b.DisableMyTeamSpeak != old.DisableMyTeamSpeak {
		var enabled uint64 = 1
		if b.DisableMyTeamSpeak {
			enabled = 0
		}
		fields = fields.number(22, enabled)
	}
	return fields, nil
}

func (a *Account) Save(ctx context.Context, base *Snapshot, next storage.Profile) (*Snapshot, error) {
	known := *base
	var cfg message
	var rawConfig *message
	if next.DisplayedBadges != base.DisplayedBadges {
		// CONFIG contains credentials. Fetch it for this patch instead of caching it.
		known.Global, known.Versions[config] = "", ""
		rawConfig = &cfg
	}
	latest, err := a.pull(ctx, &known, rawConfig)
	if err != nil {
		return nil, err
	}
	// A queued edit must compare against what we submitted, not unrelated remote changes.
	submitted := &Snapshot{Profile: next, Items: maps.Clone(base.Items), ChatUserID: latest.ChatUserID, Versions: base.Versions}
	changes := make(map[uint64]message)
	changed := func(kind uint64, id string, fields message) error {
		old := base.Items[id]
		if kind == config {
			old = cfg
		} else if !slices.Equal(old, latest.Items[id]) {
			return errors.New(locales.ItemConflict())
		}
		class := changes[kind]
		if class == nil {
			class = message{}.number(1, kind).text(2, storage.NewID())
		}
		version := storage.NewID()
		detail := message{}.text(1, id).text(2, version)
		if fields == nil {
			delete(submitted.Items, id)
			detail = detail.number(4, 1)
		} else {
			field := protowire.Number(16 + kind)
			updates := message{}.text(2, id).text(3, version).number(6, kind).number(9, uint64(time.Now().Unix()))
			if old == nil {
				updates = updates.number(4, 0).text(7, "").text(8, "")
			} else {
				updates = updates.number(4, 3).text(5, old.str(3))
			}
			var content message
			if kind == config && fields.num(3) == 0 {
				content = old.get(field).patch(fields, 2)
			} else {
				content = old.get(field).patch(fields)
			}
			plain := old.patch(updates.add(field, content))
			if kind != config {
				submitted.Items[id] = plain
			}
			detail = detail.add(3, a.seal(plain))
		}
		submitted.Versions[kind] = ""
		changes[kind] = class.add(3, detail)
		return nil
	}
	if rawConfig != nil && latest.DisplayedBadges != next.DisplayedBadges {
		if latest.DisplayedBadges != base.DisplayedBadges {
			return nil, errors.New(locales.BadgeConflict())
		}
		fields := message{}.number(3, 0)
		if next.DisplayedBadges != "" {
			fields = message{}.number(3, 1)
			ids := strings.Split(next.DisplayedBadges, ",")
			for i, id := range ids {
				if id == "" || i >= 3 || slices.Contains(ids[:i], id) {
					return nil, errors.New(locales.BadgeLimit())
				}
				fields = fields.text(2, id)
			}
		}
		id := cfg.str(2)
		if id == "" {
			id = storage.NewID()
		}
		if err := changed(config, id, fields); err != nil {
			return nil, err
		}
	}
	for _, i := range next.Identities {
		if slices.Contains(base.Profile.Identities, i) {
			continue
		}
		if slices.Contains(latest.Profile.Identities, i) {
			submitted.Items[i.ID] = latest.Items[i.ID]
			continue
		}
		key, err := i.TeamSpeakKey()
		if err != nil {
			return nil, err
		}
		fields := message{}.text(1, key).text(2, i.Name).text(3, i.Nickname)
		if i.Default {
			fields = fields.number(5, 1)
		} else {
			fields = fields.number(5, 0)
		}
		if err := changed(identities, i.ID, fields); err != nil {
			return nil, err
		}
	}
	previous := make(map[string]storage.Bookmark)
	for _, b := range base.Profile.Bookmarks {
		previous[b.ID] = b
	}

	for _, b := range next.Bookmarks {
		old := previous[b.ID]
		delete(previous, b.ID)
		if b == old {
			continue
		}
		remote := b
		if host, port, err := net.SplitHostPort(b.Address); err == nil && port == "9987" {
			remote.Address = host
		}
		if slices.Contains(latest.Profile.Bookmarks, remote) {
			submitted.Items[b.ID] = latest.Items[b.ID]
			continue
		}
		if ref := b.IdentityID; ref != "" && ref != old.IdentityID && latest.Items[ref] == nil && (base.Items[ref] != nil || submitted.Items[ref] == nil) {
			return nil, errors.New(locales.MissingIdentity())
		}
		fields, err := bookmarkFields(b, old)
		if err != nil {
			return nil, err
		}
		if len(fields) == 0 {
			continue
		}
		if err := changed(bookmarks, b.ID, fields); err != nil {
			return nil, err
		}
	}
	for id := range previous {
		if latest.Items[id] == nil {
			delete(submitted.Items, id)
			continue
		}
		if err := changed(bookmarks, id, nil); err != nil {
			return nil, err
		}
	}
	if len(changes) == 0 {
		return submitted, nil
	}
	var classes []message
	for _, kind := range []uint64{identities, bookmarks, config} {
		if data := changes[kind]; data != nil {
			classes = append(classes, data)
		}
	}
	reply, err := a.exchange(ctx, "synchronizeItems", latest.Global, classes...)
	if err != nil {
		return nil, err
	}
	if reply.num(1) != 300 {
		return nil, errors.New(locales.NotConfirmed())
	}
	return submitted, nil
}

func (a *Account) Cache(store *storage.ProfileStore, snap *Snapshot) error {
	if snap == nil {
		return store.SaveCache(a.owner, nil)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	err = store.SaveCache(a.owner, a.pending.Seal(nil, nil, data, []byte("snapshot-v1")))
	if err != nil {
		// Never reconnect with an older privacy setting after a failed replacement.
		if cleanup := store.SaveCache(a.owner, nil); cleanup != nil {
			return errors.Join(err, cleanup)
		}
	}
	return err
}

func (a *Account) Cached(store *storage.ProfileStore) (*Snapshot, error) {
	data, err := store.LoadCache(a.owner)
	if err != nil || data == nil {
		return nil, err
	}
	data, err = a.pending.Open(nil, nil, data, []byte("snapshot-v1"))
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

type pendingEdits struct {
	Base *Snapshot
	Next storage.Profile
}

func (a *Account) Stage(store *storage.ProfileStore, base *Snapshot, next storage.Profile) error {
	data, err := json.Marshal(pendingEdits{Base: base, Next: next})
	if err != nil {
		return err
	}
	return store.SavePending(a.owner, a.pending.Seal(nil, nil, data, nil))
}

func (a *Account) ClearPending(store *storage.ProfileStore) error {
	return store.SavePending(a.owner, nil)
}

func (a *Account) Restore(store *storage.ProfileStore) (*Snapshot, storage.Profile, error) {
	var edits pendingEdits
	data, err := store.LoadPending(a.owner)
	if err == nil && data != nil {
		data, err = a.pending.Open(nil, nil, data, nil)
		if err == nil {
			err = json.Unmarshal(data, &edits)
		}
	}
	return edits.Base, edits.Next, err
}
