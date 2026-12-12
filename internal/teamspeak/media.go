package teamspeak

import (
	"context"

	ts "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/file/classic"
	"github.com/honeybbq/teamspeak-go/file/s3"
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
