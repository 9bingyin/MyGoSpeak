package teamspeak

import (
	"context"
	"errors"
	"strconv"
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

type ConnectionInfo struct {
	ts.ClientConnectionInfo
	IncomingLoss, OutgoingLoss *float64
}

func (s *Session) MemberConnection(ctx context.Context, target MemberTarget) (ConnectionInfo, error) {
	cli, err := s.memberClient(target)
	if err != nil {
		return ConnectionInfo{}, err
	}
	return connectionInfo(ctx, cli, target.Session, target.ID)
}

func (s *Session) PacketLoss(ctx context.Context, gen, connection uint64) (incoming, outgoing *float64, err error) {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return nil, nil, err
	}
	info, err := connectionInfo(ctx, cli, connection, cli.ClientID())
	return info.IncomingLoss, info.OutgoingLoss, err
}

func connectionInfo(ctx context.Context, cli *tsclient.Client, session uint64, id ts.ClientID) (ConnectionInfo, error) {
	if cli.Session() != session {
		return ConnectionInfo{}, ErrStaleSession
	}
	// Keep field presence from the same response: the SDK decodes absent loss as zero.
	var row map[string]string
	commands := ts.NewCommands(ts.ExecutorFunc(func(ctx context.Context, req ts.Request) ([]map[string]string, error) {
		rows, err := cli.Send(ctx, req)
		if len(rows) > 0 {
			row = rows[0]
		}
		return rows, err
	}))
	info, err := commands.GetClientConnectionInfo(ctx, id)
	if err != nil {
		return ConnectionInfo{}, err
	}
	// The server omits our own ping. Use the samples we report to it.
	if id == cli.ClientID() {
		if rtt, ok := cli.RoundTrip(); ok {
			info.Ping, info.PingDeviation = rtt.Mean, rtt.Deviation
		}
	}
	if cli.Session() != session {
		return ConnectionInfo{}, ErrStaleSession
	}
	return ConnectionInfo{
		ClientConnectionInfo: info,
		IncomingLoss:         lossRatio(row["connection_server2client_packetloss_total"]),
		OutgoingLoss:         lossRatio(row["connection_client2server_packetloss_total"]),
	}, nil
}

func lossRatio(value string) *float64 {
	ratio, err := strconv.ParseFloat(value, 64)
	if err == nil && ratio >= 0 && ratio <= 1 {
		return &ratio
	}
	return nil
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
