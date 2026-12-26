package teamspeak

import (
	"context"
	"slices"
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
	FromChannel         ts.ChannelID
}

type MemberAction int

const (
	Poke MemberAction = iota + 1
	KickChannel
	KickServer
	BanServer
)

func (target MemberTarget) matches(member ts.ClientEntry) bool {
	return target.UID != "" && member.UID != nil && *member.UID == target.UID
}

func (s *Session) memberClient(target MemberTarget) (*tsclient.Client, error) {
	cli, err := s.connectedSession(target.Generation, target.Session)
	if err != nil {
		return nil, err
	}
	member, ok := cli.View().Client(target.ID)
	if !ok || !target.matches(member) {
		return nil, ErrMemberGone
	}
	return cli, nil
}

// MoveMembers validates the entire selection before sending one server command.
func (s *Session) MoveMembers(ctx context.Context, targets []MemberTarget, channelID ts.ChannelID, password string) error {
	if len(targets) == 0 {
		return nil
	}
	first := targets[0]
	cli, err := s.activeConnectedClient(first.Generation)
	if err != nil {
		return err
	}
	ids, err := moveClientIDs(targets, channelID, cli.View().Client)
	if cli.Session() != first.Session {
		return ErrStaleSession
	}
	if err != nil || len(ids) == 0 {
		return err
	}
	self := cli.ClientID()
	if err := cli.MoveClients(ctx, ids, channelID, ts.MoveClientsOptions{Password: password}); err != nil {
		return err
	}
	if slices.Contains(ids, self) {
		s.rememberChannel(cli, first.Session, channelID, password)
	}
	return nil
}

func moveClientIDs(targets []MemberTarget, channelID ts.ChannelID, lookup func(ts.ClientID) (ts.ClientEntry, bool)) ([]ts.ClientID, error) {
	ids := make([]ts.ClientID, 0, len(targets))
	for _, target := range targets {
		if target.Generation != targets[0].Generation || target.Session != targets[0].Session {
			return nil, ErrStaleSession
		}
		member, ok := lookup(target.ID)
		if !ok || !target.matches(member) || member.Type != ts.ClientTypeVoice {
			return nil, ErrMemberGone
		}
		if member.ChannelID == channelID {
			continue
		}
		if member.ChannelID != target.FromChannel {
			return nil, ErrMemberGone
		}
		ids = append(ids, target.ID)
	}
	return ids, nil
}

const ConnectionInfoInterval = 5 * time.Second

type ConnectionInfo struct {
	ts.ClientConnectionInfo
	IncomingLoss, OutgoingLoss *float64
	outgoingSpeechLoss         *float64
}

func (s *Session) MemberConnection(ctx context.Context, target MemberTarget) (ConnectionInfo, error) {
	cli, err := s.memberClient(target)
	if err != nil {
		return ConnectionInfo{}, err
	}
	if target.ID == cli.ClientID() {
		return s.selfConnectionInfo(ctx, cli, target.Session)
	}
	return connectionInfo(ctx, cli, target.Session, target.ID)
}

func (s *Session) PacketLoss(ctx context.Context, gen, connection uint64) (incoming, outgoing *float64, err error) {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return nil, nil, err
	}
	info, err := s.selfConnectionInfo(ctx, cli, connection)
	return info.IncomingLoss, info.OutgoingLoss, err
}

func (s *Session) connectedSession(gen, connection uint64) (*tsclient.Client, error) {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return nil, err
	}
	if cli.Session() != connection {
		return nil, ErrStaleSession
	}
	return cli, nil
}

func (s *Session) ServerVariables(ctx context.Context, gen, connection uint64) (ts.Properties, error) {
	cli, err := s.connectedSession(gen, connection)
	if err != nil {
		return nil, err
	}
	return cli.GetServerVariables(ctx)
}

func (s *Session) selfConnectionInfo(ctx context.Context, cli *tsclient.Client, session uint64) (ConnectionInfo, error) {
	s.mu.RLock()
	read := s.selfInfo
	current := s.client == cli && s.syncedSession == session
	s.mu.RUnlock()
	if !current || read == nil || cli.Session() != session {
		return ConnectionInfo{}, ErrStaleSession
	}
	return read(ctx)
}

// The encoder and connection panels share one sample per session. Waiting for
// another reader must be cancellable so detaching voice never waits for a UI request.
func shareConnectionInfo(query func(context.Context) (ConnectionInfo, error)) func(context.Context) (ConnectionInfo, error) {
	gate := make(chan struct{}, 1)
	var sample ConnectionInfo
	var updated time.Time
	return func(ctx context.Context) (ConnectionInfo, error) {
		select {
		case <-ctx.Done():
			return ConnectionInfo{}, ctx.Err()
		case gate <- struct{}{}:
			defer func() { <-gate }()
		}
		if !updated.IsZero() && time.Since(updated) < ConnectionInfoInterval {
			return sample, nil
		}
		info, err := query(ctx)
		if err != nil {
			return ConnectionInfo{}, err
		}
		sample, updated = info, time.Now()
		return sample, nil
	}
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
		outgoingSpeechLoss:   lossRatio(row["connection_client2server_packetloss_speech"]),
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
		return ErrCannotTargetSelf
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
