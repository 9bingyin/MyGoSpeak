package teamspeak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	ts "github.com/honeybbq/teamspeak-go"
	tsclient "github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/commands"
	"github.com/honeybbq/teamspeak-go/file/classic"
	"github.com/honeybbq/teamspeak-go/file/s3"

	"mygospeak/internal/myteamspeak"
	"mygospeak/internal/netproxy"
)

// Artwork identifies an icon or a particular revision of a member's avatar.
type Artwork struct {
	Icon   ts.IconID
	UID    ts.UID
	Avatar string
}

func (s *Session) DownloadArtwork(ctx context.Context, gen uint64, key Artwork) ([]byte, error) {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return nil, err
	}
	return downloadArtwork(ctx, cli, key)
}

func s3Files(cli *tsclient.Client) *s3.Files {
	return s3.New(cli, s3.Options{Transfer: s3.TransferOptions{
		HTTPClient: &http.Client{Transport: netproxy.Default().Transport()},
	}})
}

func downloadArtwork(ctx context.Context, cli *tsclient.Client, key Artwork) (data []byte, err error) {
	if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
		files := s3Files(cli)
		if key.Icon != 0 {
			data, _, err = files.DownloadIcon(ctx, key.Icon, s3.TransferOptions{})
		} else {
			data, _, err = files.DownloadAvatar(ctx, key.UID, s3.TransferOptions{})
		}
	} else {
		files := classic.New(cli, classic.Options{})
		if key.Icon != 0 {
			data, _, err = files.DownloadIcon(ctx, key.Icon, classic.TransferOptions{})
		} else {
			data, _, err = files.DownloadAvatar(ctx, key.UID, classic.TransferOptions{})
		}
	}
	return data, err
}

type VoiceProfile struct{ Certificate, Avatar, Badges []byte }

type ProfileProvider interface {
	HasVoiceIdentity() bool
	VoiceOption() (tsclient.Option, error)
	VoiceProfile(context.Context, string) (VoiceProfile, error)
	UserTag(context.Context, string) (string, error)
}

// AccountProfile has stable identity even when the underlying provider is not comparable.
type AccountProfile struct{ ProfileProvider }

func (s *Session) PublishProfile(ctx context.Context, gen, connection uint64, badges, matrix string) error {
	s.mu.RLock()
	cli, user := s.client, s.account
	s.mu.RUnlock()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		if cli == nil || s.client != cli || s.generation != gen || !s.shareAccount ||
			s.account != user || cli.Session() != connection || cli.Status() != ts.StatusConnected {
			return ErrStaleSession
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}

	var failures []error
	send := func(cmd string) {
		if check() != nil {
			return
		}
		if _, err := cli.Exec(ctx, cmd); err != nil {
			failures = append(failures, err)
		}
	}
	profile, err := user.VoiceProfile(ctx, badges)
	if err != nil {
		failures = append(failures, err)
	}
	if len(profile.Certificate) != 0 {
		cmd := "updatemytsdata myts_certificate=" + commands.Escape(string(profile.Certificate))
		if len(profile.Avatar) > 0 {
			cmd += " myts_avatar=" + commands.Escape(string(profile.Avatar))
		}
		// Omit badges on lookup failure. An empty value clears them.
		if profile.Badges != nil {
			cmd += " myts_signed_badge=" + commands.Escape(string(profile.Badges))
		}
		send(cmd)
	}
	if tag, err := user.UserTag(ctx, matrix); err != nil {
		failures = append(failures, err)
	} else if tag != "" {
		send("clientupdate client_user_tag=" + commands.Escape(tag))
	}
	if err := check(); err != nil {
		return err
	}
	if len(failures) == 1 {
		return failures[0]
	}
	return errors.Join(failures...)
}

type ImageUploader interface {
	UploadImage(context.Context, string, string, string, []byte) (myteamspeak.ChatFile, error)
}

type ImageUpload struct {
	Account       ImageUploader
	ChatUserID    string
	Name, Caption string
	Data          []byte
	uploaded      *myteamspeak.ChatFile
}

func (s *Session) SendImage(ctx context.Context, gen uint64, channel ts.ChannelID, image *ImageUpload) error {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return err
	}
	if channel == 0 || cli.ChannelID() != channel {
		return ErrStaleSession
	}
	// Keep the uploaded reference when the subsequent text command fails.
	if image.uploaded == nil {
		if len(image.Data) == 0 || len(image.Data) > myteamspeak.MaxImageBytes {
			return ErrBadImageSize
		}
		if image.Account != nil && image.ChatUserID != "" {
			s.mu.RLock()
			serverUID := s.serverUID
			active := s.client == cli
			s.mu.RUnlock()
			if !active {
				return ErrStaleSession
			}
			file, err := image.Account.UploadImage(ctx, serverUID, image.ChatUserID, image.Name, image.Data)
			if err != nil {
				return err
			}
			image.uploaded = &file
		} else {
			err = uploadChannelImage(ctx, cli, channel, image.Name, image.Data)
			if err != nil {
				return err
			}
			image.uploaded = &myteamspeak.ChatFile{Name: image.Name}
		}
		image.Data = nil
	}
	var body string
	if file := *image.uploaded; file.ID != "" {
		file.Body = image.Caption
		if file.Body == "" {
			file.Body = file.Name
		}
		msg, err := json.Marshal(file)
		if err != nil {
			return err
		}
		body = string(msg)
	} else {
		body = strings.TrimSpace(fmt.Sprintf("[img]ts3image://%s?channel=%d&path=/[/img]\n%s", image.Name, channel, image.Caption))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cli.ChannelID() != channel {
		return ErrStaleSession
	}
	if err := cli.SendChannelMessage(ctx, body); err != nil {
		return err
	}
	s.publishNotification(cli, gen, Notification{Kind: "sent", Channel: channel})
	return nil
}

func (s *Session) DownloadChannelImage(ctx context.Context, gen uint64, channel ts.ChannelID, path string) ([]byte, error) {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return nil, err
	}
	if channel == 0 || cli.ChannelID() != channel {
		return nil, ErrStaleSession
	}
	return downloadChannelImage(ctx, cli, channel, path)
}

func (s *Session) DownloadServerBanner(ctx context.Context, gen, connection uint64, channel ts.ChannelID, path string) ([]byte, error) {
	cli, err := s.connectedSession(gen, connection)
	if err != nil {
		return nil, err
	}
	return downloadChannelImage(ctx, cli, channel, path)
}

func uploadChannelImage(ctx context.Context, cli *tsclient.Client, channel ts.ChannelID, name string, data []byte) error {
	if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
		return s3Files(cli).Upload(ctx, channel, "/"+name, data, s3.UploadOptions{})
	}
	return classic.New(cli, classic.Options{}).Upload(ctx, channel, "/"+name, data, classic.UploadOptions{})
}

func downloadChannelImage(ctx context.Context, cli *tsclient.Client, channel ts.ChannelID, path string) ([]byte, error) {
	if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
		return s3Files(cli).Download(ctx, channel, path, s3.DownloadOptions{MaxSize: myteamspeak.MaxImageBytes})
	}
	return classic.New(cli, classic.Options{}).Download(ctx, channel, path, classic.DownloadOptions{MaxSize: myteamspeak.MaxImageBytes})
}
