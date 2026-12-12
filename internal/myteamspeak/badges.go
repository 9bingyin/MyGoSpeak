package myteamspeak

import (
	"context"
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
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("无法读取徽章列表")
	}
	catalog, err := readMessage(resp.Body)
	if err != nil {
		return nil, err
	}
	result := make(map[string]Badge)
	for _, item := range catalog.all(3) {
		if url := item.str(3); strings.HasPrefix(url, origin) {
			result[item.str(1)] = Badge{item.str(2), url + ".svg"}
		}
	}
	return result, nil
}

func (a *Account) BadgeIDs(ctx context.Context) ([]string, error) {
	reply, err := call(ctx, "user", "getBadges", message{}.text(1, a.session))
	if err != nil {
		return nil, err
	}
	if code := reply.num(2); code != 0 {
		return nil, fmt.Errorf("读取徽章失败（%d）", code)
	}
	var ids []string
	for _, entry := range reply.all(1) {
		ids = append(ids, entry.str(1))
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
	case 110:
		return errors.New("兑换码无效")
	case 112:
		return errors.New("已拥有该徽章")
	default:
		return fmt.Errorf("无法兑换徽章（%d）", reply.num(3))
	}
}
