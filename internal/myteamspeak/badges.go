package myteamspeak

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type Badge struct{ Name, URL string }

func Badges(ctx context.Context) (map[string]Badge, error) {
	const origin = "https://badges-content.teamspeak.com/"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"list", nil)
	if err != nil {
		return nil, err
	}
	catalog, err := requestMessage(req, true)
	if err != nil {
		return nil, err
	}
	result := make(map[string]Badge)
	for _, item := range catalog.all(3) {
		if url := item.str(3); strings.HasPrefix(url, origin) {
			result[strings.ToLower(item.str(1))] = Badge{item.str(2), url + ".svg"}
		}
	}
	return result, nil
}

func (a *Account) BadgeIDs(ctx context.Context) ([]string, error) {
	reply, err := call(ctx, "user", "getBadges", message{}.text(1, a.session))
	if err != nil {
		return nil, err
	}
	if code := reply.num(2); code == 109 {
		return nil, ErrSessionExpired
	} else if code != 0 {
		return nil, fmt.Errorf("读取徽章失败（%d）", code)
	}
	var ids []string
	for _, entry := range reply.all(1) {
		ids = append(ids, strings.ToLower(entry.str(1)))
	}
	return ids, nil
}

func (a *Account) RedeemBadge(ctx context.Context, code string) error {
	reply, err := call(ctx, "user", "redeemBadgeCode", message{}.text(1, code).text(2, a.session))
	if err != nil {
		return err
	}
	if reply.num(1) == 1 {
		return nil
	}
	switch reply.num(3) {
	case 109:
		return ErrSessionExpired
	case 110:
		return errors.New("兑换码无效")
	case 112:
		return errors.New("已拥有该徽章")
	default:
		return fmt.Errorf("无法兑换徽章（%d）", reply.num(3))
	}
}

// VoiceProfile contains only public, server-verifiable fields from myTeamSpeak.
type VoiceProfile struct {
	Certificate, Avatar, Badges []byte
}

func (a *Account) VoiceProfile(ctx context.Context, displayed string) (VoiceProfile, error) {
	if len(a.certificate) == 0 {
		return VoiceProfile{}, errors.New("请重新登录 myTeamSpeak 获取账户证书")
	}
	profile := VoiceProfile{Certificate: a.certificate}
	if av := a.signedAvatar; av.valid() && av.get(1) != nil && av.num(2) != 0 && len(av.get(3)) == ed25519.SignatureSize {
		profile.Avatar = av
	}
	if displayed == "" {
		return profile, nil
	}
	reply, err := call(ctx, "user", "getSignedBadges", message{}.text(1, a.session))
	if err != nil {
		return VoiceProfile{}, err
	}
	if code := reply.num(2); code == 109 {
		return VoiceProfile{}, ErrSessionExpired
	} else if code != 0 {
		return VoiceProfile{}, fmt.Errorf("读取签名徽章失败（%d）", code)
	}
	signed := make(map[string]message)
	for _, item := range reply.get(1).all(1) {
		if item.valid() && len(item.get(2)) == ed25519.SignatureSize && item.num(3) != 0 {
			signed[strings.ToLower(item.get(1).str(1))] = item
		}
	}
	var list message
	for id := range strings.SplitSeq(strings.ToLower(displayed), ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		item := signed[id]
		if item == nil {
			return VoiceProfile{}, errors.New("未取得佩戴徽章的签名，请重新同步账户")
		}
		list = list.add(1, item)
		delete(signed, id)
	}
	profile.Badges = list
	return profile, nil
}
