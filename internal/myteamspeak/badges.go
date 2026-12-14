package myteamspeak

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"strings"

	"teamspeak-client/locales"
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

// A badge service error alone must not invalidate the local account.
func (a *Account) checkSession(ctx context.Context, session string) error {
	reply, err := call(ctx, "authentication", "session", message{}.text(1, session))
	if err != nil {
		return err
	}
	switch status := reply.num(1); status {
	case 102:
		return nil
	case 103:
		return a.renew(ctx, session)
	case 104:
		return ErrUnavailable
	default:
		return errors.New(locales.SessionCode(int(status)))
	}
}

func (a *Account) readBadges(ctx context.Context, method string) (message, error) {
	session := a.sessionID()
	reply, err := call(ctx, "user", method, message{}.text(1, session))
	if err != nil || reply.num(2) != 109 {
		return reply, err
	}
	if err := a.checkSession(ctx, session); err != nil {
		return nil, err
	}
	return call(ctx, "user", method, message{}.text(1, a.sessionID()))
}

func (a *Account) BadgeIDs(ctx context.Context) ([]string, error) {
	reply, err := a.readBadges(ctx, "getBadges")
	if err != nil {
		return nil, err
	}
	if code := reply.num(2); code != 0 {
		return nil, errors.New(locales.BadgesCode(int(code)))
	}
	var ids []string
	for _, entry := range reply.all(1) {
		ids = append(ids, strings.ToLower(entry.str(1)))
	}
	return ids, nil
}

var ErrBadgeUnconfirmed = locales.NewError(locales.BadgeUnconfirmed)

func (a *Account) RedeemBadge(ctx context.Context, code string) error {
	session := a.sessionID()
	reply, err := call(ctx, "user", "redeemBadgeCode", message{}.text(1, code).text(2, session))
	if err != nil {
		return err
	}
	if reply.num(1) == 1 {
		return nil
	}
	switch reply.num(3) {
	case 109:
		if err := a.checkSession(ctx, session); err != nil {
			return err
		}
		// Never replay a redemption: the server may have already consumed the code.
		return ErrBadgeUnconfirmed
	case 110:
		return errors.New(locales.InvalidCode())
	case 112:
		return errors.New(locales.AlreadyOwned())
	default:
		return errors.New(locales.RedeemCode(int(reply.num(3))))
	}
}

// VoiceProfile contains only public, server-verifiable fields from myTeamSpeak.
type VoiceProfile struct {
	Certificate, Avatar, Badges []byte
}

func (a *Account) VoiceProfile(ctx context.Context, displayed string) (VoiceProfile, error) {
	if len(a.certificate) == 0 {
		return VoiceProfile{}, errors.New(locales.NeedCertificate())
	}
	profile := VoiceProfile{Certificate: a.certificate}
	if av := a.signedAvatar; av.valid() && av.get(1) != nil && av.num(2) != 0 && len(av.get(3)) == ed25519.SignatureSize {
		profile.Avatar = av
	}
	if displayed == "" {
		profile.Badges = []byte{}
		return profile, nil
	}
	reply, err := a.readBadges(ctx, "getSignedBadges")
	if err != nil {
		return profile, err
	}
	if code := reply.num(2); code != 0 {
		return profile, errors.New(locales.SignedBadgesCode(int(code)))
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
			return profile, errors.New(locales.NoBadgeSignature())
		}
		list = list.add(1, item)
		delete(signed, id)
	}
	profile.Badges = list
	return profile, nil
}
