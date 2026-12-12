package teamspeak

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/commands"
	"github.com/honeybbq/teamspeak-go/file/classic"
	"github.com/honeybbq/teamspeak-go/file/s3"

	"teamspeak-client/internal/myteamspeak"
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
	var data []byte
	if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
		files := s3.New(cli, s3.Options{})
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

func (s *Session) PublishProfile(ctx context.Context, target MemberTarget, profile myteamspeak.VoiceProfile) error {
	cli, err := s.memberClient(target)
	if err != nil {
		return err
	}
	if cli.ClientID() != target.ID || len(profile.Certificate) == 0 {
		return ts.ErrInvalidCommand
	}
	cmd := "updatemytsdata myts_certificate=" + commands.Escape(string(profile.Certificate))
	if len(profile.Avatar) > 0 {
		cmd += " myts_avatar=" + commands.Escape(string(profile.Avatar))
	}
	cmd += " myts_signed_badge=" + commands.Escape(string(profile.Badges))
	_, err = cli.Exec(ctx, cmd)
	return err
}

func (s *Session) UploadAvatar(ctx context.Context, target MemberTarget, data []byte) error {
	cli, err := s.memberClient(target)
	if err != nil {
		return err
	}
	if cli.ClientID() != target.ID || len(data) == 0 {
		return ts.ErrInvalidCommand
	}
	if self := cli.View().Self; self == nil || self.Avatar != nil && *self.Avatar != "" {
		return errors.New("当前服务器已有头像")
	}
	if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
		_, err = s3.New(cli, s3.Options{}).UploadAvatar(ctx, data, s3.TransferOptions{})
	} else {
		_, err = classic.New(cli, classic.Options{}).UploadAvatar(ctx, data, classic.TransferOptions{})
	}
	return err
}

type ImageUpload struct {
	Account       *myteamspeak.Account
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
			return errors.New("图片大小无效")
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
			if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
				err = s3.New(cli, s3.Options{}).Upload(ctx, channel, "/"+image.Name, image.Data, s3.UploadOptions{})
			} else {
				err = classic.New(cli, classic.Options{}).Upload(ctx, channel, "/"+image.Name, image.Data, classic.UploadOptions{})
			}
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
	return cli.SendChannelMessage(ctx, body)
}

func (s *Session) DownloadChannelImage(ctx context.Context, gen uint64, channel ts.ChannelID, path string) ([]byte, error) {
	cli, err := s.activeConnectedClient(gen)
	if err != nil {
		return nil, err
	}
	if channel == 0 || cli.ChannelID() != channel {
		return nil, ErrStaleSession
	}
	if cli.ServerCapabilities().HasExtension(ts.ServerExtensionS3) {
		return s3.New(cli, s3.Options{}).Download(ctx, channel, path, s3.DownloadOptions{MaxSize: myteamspeak.MaxImageBytes})
	}
	return classic.New(cli, classic.Options{}).Download(ctx, channel, path, classic.DownloadOptions{MaxSize: myteamspeak.MaxImageBytes})
}
