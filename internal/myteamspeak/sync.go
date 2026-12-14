package myteamspeak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"teamspeak-client/internal/storage"
)

const (
	bookmarks    = 0
	identities   = 1
	config       = 5
	folders      = 6
	emptyVersion = "00000000-0000-0000-0000-000000000000"
)

var ErrSessionExpired = errors.New("登录已过期，请重新登录")

// Snapshot retains the base for optimistic edits, including fields this client doesn't expose.
type Snapshot struct {
	Profile         storage.Profile
	Items           map[string]message
	DisplayedBadges string
	ChatUserID      string
	global          string
}

func (a *Account) exchange(ctx context.Context, method, version string, classes ...message) (message, error) {
	req := message{}.text(1, a.session)
	for _, class := range classes {
		req = req.add(2, class)
	}
	reply, err := call(ctx, "synchronization", method, req.text(3, version).number(4, 1))
	if err != nil {
		return nil, err
	}
	switch code := reply.num(1); code {
	case 300, 301, 302:
		return reply, nil
	case 102:
		return nil, ErrSessionExpired
	default:
		return nil, fmt.Errorf("同步失败（%d）", code)
	}
}

func (a *Account) Pull(ctx context.Context) (*Snapshot, error) {
	var request []message
	for _, class := range []uint64{bookmarks, identities, config, folders} {
		request = append(request, message{}.number(1, class).text(2, emptyVersion))
	}
	reply, err := a.exchange(ctx, "requestServerItems", emptyVersion, request...)
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{global: reply.str(3), Items: make(map[string]message)}
	var order []string
	for _, class := range reply.all(2) {
		kind := class.num(1)
		if !class.valid() {
			return nil, errors.New("同步列表损坏")
		}
		if kind != bookmarks && kind != identities && kind != config && kind != folders || class.num(4) != 0 {
			continue
		}
		for _, entry := range class.all(3) {
			if !entry.valid() {
				return nil, errors.New("同步条目损坏")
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
				return nil, errors.New("同步条目无效或重复")
			}
			if kind == config {
				// Keep the public Matrix ID, never the chat password or tokens.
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
					snap.DisplayedBadges = strings.Join(ids, ",")
				}
				continue
			}
			snap.Items[id] = item
			order = append(order, id)
			if kind == identities {
				key, err := storage.ParseKey(content.str(1))
				if err != nil {
					return nil, err
				}
				snap.Profile.Identities = append(snap.Profile.Identities, storage.Identity{ID: id, Key: key.Export(), Name: content.str(2), Nickname: content.str(3), Default: content.num(5) != 0})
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
				return nil, errors.New("书签文件夹循环引用")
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
			return nil, errors.New("书签端口无效")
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
	latest, err := a.Pull(ctx)
	if err != nil {
		return nil, err
	}
	// A queued edit must compare against what we submitted, not unrelated remote changes.
	submitted := &Snapshot{Profile: next, Items: maps.Clone(base.Items), DisplayedBadges: latest.DisplayedBadges, ChatUserID: latest.ChatUserID}
	changes := make(map[uint64]message)
	changed := func(kind uint64, id string, fields message) error {
		old := base.Items[id]
		if !slices.Equal(old, latest.Items[id]) {
			return errors.New("同一条目已在其他设备修改，请重新加载云端资料")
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
			plain := old.patch(updates.add(field, old.get(field).patch(fields)))
			submitted.Items[id] = plain
			detail = detail.add(3, a.seal(plain))
		}
		changes[kind] = class.add(3, detail)
		return nil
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
			return nil, errors.New("关联的身份不存在")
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
	for _, kind := range []uint64{identities, bookmarks} {
		if data := changes[kind]; data != nil {
			classes = append(classes, data)
		}
	}
	reply, err := a.exchange(ctx, "synchronizeItems", latest.global, classes...)
	if err != nil {
		return nil, err
	}
	if reply.num(1) != 300 {
		return nil, errors.New("云端未确认修改")
	}
	return submitted, nil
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
	if err == nil && len(data) > 0 {
		data, err = a.pending.Open(nil, nil, data, nil)
		if err == nil {
			err = json.Unmarshal(data, &edits)
		}
	}
	return edits.Base, edits.Next, err
}
