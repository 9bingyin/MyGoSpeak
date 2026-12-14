package myteamspeak

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"mygospeak/locales"
)

const MaxImageBytes = 16 << 20

// ChatFile is the text envelope sent to a voice channel. Signed URLs stay private.
type ChatFile struct {
	Type string `json:"msg_type"`
	ID   string `json:"file_id"`
	User string `json:"chat_user_id"`
	Name string `json:"file_name"`
	Size int64  `json:"file_size"`
	Body string `json:"body"`
	V2   bool   `json:"v2"`
}

func (a *Account) fileInfo(ctx context.Context, serverUID, user, id string) (message, error) {
	if a == nil {
		return nil, errors.New(locales.SignInToView())
	}
	// Voice chat attachments use the Matrix localpart and the server UID in uppercase hex.
	local, domain, ok := strings.Cut(strings.TrimPrefix(user, "@"), ":")
	if !ok || local == "" || domain == "" {
		return nil, errors.New(locales.InvalidSender())
	}
	uid, err := base64.StdEncoding.DecodeString(serverUID)
	if err != nil {
		return nil, err
	}
	if len(uid) == 0 {
		return nil, errors.New(locales.NoServerId())
	}
	method := "requestUploadFile"
	req := message{}.text(1, a.sessionID()).text(2, local).text(3, strings.ToUpper(hex.EncodeToString(uid)))
	if id != "" {
		method = "requestDownloadFile"
		req = req.text(4, id)
	}
	info, err := call(ctx, "user", method, req)
	if err != nil {
		return nil, err
	}
	switch info.num(2) {
	case 107:
		return nil, errors.New(locales.ImageRejected())
	case 109:
		return nil, ErrSessionExpired
	}
	if info.num(1) != 1 {
		return nil, errors.New(locales.AttachmentCode(int(info.num(2))))
	}
	signed, err := url.Parse(info.str(6))
	if err != nil || signed.Scheme != "https" || signed.Hostname() == "" || signed.User != nil {
		return nil, errors.New(locales.InvalidAttachmentURL())
	}
	return info, nil
}

func sendFileRequest(ctx context.Context, method, signedURL string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, signedURL, body)
	if err != nil {
		return nil, errors.New(locales.InvalidURL())
	}
	// Both GET and PUT signatures include this exact content type.
	req.Header.Set("Content-Type", "text/plain")
	return doRequest(req)
}

func (a *Account) DownloadImage(ctx context.Context, serverUID string, file ChatFile) ([]byte, error) {
	if file.ID == "" || file.User == "" || file.Size <= 0 || file.Size > MaxImageBytes {
		return nil, errors.New(locales.InvalidImageInfo())
	}
	info, err := a.fileInfo(ctx, serverUID, file.User, file.ID)
	if err != nil {
		return nil, err
	}
	resp, err := sendFileRequest(ctx, http.MethodGet, info.str(6), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(locales.DownloadCode(resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, file.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != file.Size {
		return nil, errors.New(locales.SizeMismatch())
	}
	return data, nil
}

func (a *Account) UploadImage(ctx context.Context, serverUID, user, name string, data []byte) (ChatFile, error) {
	if user == "" || len(data) == 0 || len(data) > MaxImageBytes {
		return ChatFile{}, errors.New(locales.InvalidImageAccount())
	}
	info, err := a.fileInfo(ctx, serverUID, user, "")
	if err != nil {
		return ChatFile{}, err
	}
	id := info.str(5)
	if strings.TrimSpace(id) == "" {
		return ChatFile{}, errors.New(locales.MissingFileId())
	}
	resp, err := sendFileRequest(ctx, http.MethodPut, info.str(6), bytes.NewReader(data))
	if err != nil {
		return ChatFile{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return ChatFile{}, errors.New(locales.UploadCode(resp.StatusCode))
	}
	return ChatFile{Type: "ts.file.myts", ID: id, User: user, Name: name, Size: int64(len(data)), Body: name, V2: true}, nil
}
