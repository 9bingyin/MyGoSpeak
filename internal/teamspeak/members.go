package teamspeak

import (
	"context"
	"errors"
	"time"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
)

// A client ID can be reused after a leave or an automatic reconnect.
type MemberTarget struct {
	Generation, Session uint64
	ID                  ts.ClientID
	UID                 ts.UID
}

type MemberAction string

const (
	Poke        MemberAction = "戳一下"
	KickChannel MemberAction = "踢出频道"
	KickServer  MemberAction = "踢出服务器"
	BanServer   MemberAction = "从服务器封禁"
)

func (s *Session) memberClient(target MemberTarget) (*tsclient.Client, error) {
	cli, err := s.activeConnectedClient(target.Generation)
	if err != nil {
		return nil, err
	}
	if cli.Session() != target.Session {
		return nil, ErrStaleSession
	}
	member, ok := cli.View().Client(target.ID)
	if !ok || member.UID == nil || *member.UID != target.UID || target.UID == "" {
		return nil, errors.New("成员已离开，请重新选择")
	}
	return cli, nil
}

func (s *Session) MemberConnection(ctx context.Context, target MemberTarget) (ts.ClientConnectionInfo, error) {
	cli, err := s.memberClient(target)
	if err != nil {
		return ts.ClientConnectionInfo{}, err
	}
	return cli.GetClientConnectionInfo(ctx, target.ID)
}

func (s *Session) ActOnMember(ctx context.Context, target MemberTarget, action MemberAction, message string, duration time.Duration) error {
	cli, err := s.memberClient(target)
	if err != nil {
		return err
	}
	if target.ID == cli.ClientID() {
		return errors.New("无法对自己执行此操作")
	}
	switch action {
	case Poke:
		return cli.PokeClient(ctx, target.ID, message)
	case KickChannel, KickServer:
		reason := ts.ReasonKickChannel
		if action == KickServer {
			reason = ts.ReasonKickServer
		}
		return cli.KickClient(ctx, target.ID, reason, ts.ClientKickOptions{ReasonMessage: message})
	case BanServer:
		_, err := cli.BanClient(ctx, target.ID, ts.BanClientOptions{Reason: message, Duration: duration})
		return err
	default:
		return ts.ErrInvalidCommand
	}
}
