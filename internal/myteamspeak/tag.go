package myteamspeak

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"teamspeak-client/locales"
)

// UserTag uses the service-issued public identifier token, never the login session.
func (a *Account) UserTag(ctx context.Context, matrix string) (string, error) {
	if matrix == "" {
		return "", nil
	}
	session := a.sessionID()
	tag, err := userTag(ctx, session, matrix)
	if err != ErrSessionExpired {
		return tag, err
	}
	if err := a.renew(ctx, session); err != nil {
		return "", err
	}
	return userTag(ctx, a.sessionID(), matrix)
}

func userTag(ctx context.Context, session, matrix string) (string, error) {
	request := message{}.text(1, session).text(2, matrix)
	reply, err := call(ctx, "tschat", "getActiveIdentifierList", request)
	if err != nil {
		return "", err
	}
	if err := chatStatus(reply.get(2)); err != nil {
		return "", err
	}
	var tag string
	for _, entry := range reply.all(1) {
		if entry.num(3) != 1 {
			continue
		}
		if tag != "" || entry.str(2) != matrix {
			return "", errors.New(locales.ChatMismatch())
		}
		tag = entry.str(1)
	}
	if tag == "" {
		return "", nil
	}
	if strings.IndexFunc(tag, unicode.IsControl) >= 0 || len([]rune(tag)) > 100 {
		return "", errors.New(locales.BadChatId())
	}
	reply, err = call(ctx, "tschat", "requestSignedAllowedIdentifierList", request)
	if err != nil {
		return "", err
	}
	if status := reply.get(2); status != nil {
		if err := chatStatus(status); err != nil {
			return "", err
		}
	}
	token := reply.get(1)
	if len(token) > 8192 || !token.valid() || len(token.get(1)) != ed25519.SignatureSize || len(token.get(2)) == 0 || token.num(3) == 0 ||
		!slices.ContainsFunc(token.get(4).all(1), func(id message) bool { return string(id) == tag }) {
		return "", errors.New(locales.NoTagSignature())
	}
	data, err := json.Marshal(struct {
		Token   []byte `json:"myts_token"`
		Tag     string `json:"tag"`
		Updated int64  `json:"updated"`
	}{token, tag, time.Now().UnixMilli()})
	if err != nil {
		return "", err
	}
	if len(data) > 1024 {
		return "", errors.New(locales.TagTooLong())
	}
	return string(data), nil
}

func chatStatus(status message) error {
	switch code := status.num(1); code {
	case 1:
		return nil
	case 5:
		return ErrSessionExpired
	default:
		return errors.New(locales.TagCode(int(code)))
	}
}
