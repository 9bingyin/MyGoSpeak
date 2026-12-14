// Package myteamspeak implements the TeamSpeak desktop account and encrypted sync protocol.
package myteamspeak

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math/bits"
	"regexp"
	"strings"

	tsclient "github.com/honeybbq/teamspeak-go/client"
)

type Account struct {
	Name, Email, Avatar                  string
	voiceData, certificate, signedAvatar message
	session                              string
	owner                                string
	itemKey                              []byte
	pending                              cipher.AEAD
	block                                cipher.Block
}

func Login(ctx context.Context, email, password string) (*Account, error) {
	email = strings.TrimSpace(email)
	lower := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, email)
	derive := func(purpose string, size int) ([]byte, error) {
		return pbkdf2.Key(sha512.New, password, []byte(lower+purpose+password), 10000, size)
	}
	token, err := derive("ts3Login", 48)
	if err != nil {
		return nil, err
	}
	reply, err := call(ctx, "authentication", "login", message{}.text(1, email).text(2, base64.StdEncoding.EncodeToString(token)))
	if err != nil {
		return nil, err
	}
	switch code := reply.num(5); code {
	case 200:
	case 201:
		return nil, ErrUnavailable
	case 202:
		return nil, errors.New("登录失败，请检查邮箱、密码及账号验证方式")
	case 203:
		return nil, errors.New("请先验证账户邮箱")
	default:
		return nil, fmt.Errorf("myTeamSpeak 登录失败（%d）", code)
	}
	a := &Account{Name: reply.str(8), Email: email, session: reply.str(2), owner: reply.str(4)}
	a.voiceData = bytes.Clone(reply.get(9))
	a.certificate = bytes.Clone(reply.get(10).get(1))
	a.signedAvatar = bytes.Clone(reply.get(11))
	for _, image := range a.signedAvatar.get(1).all(1) {
		if url := AvatarURL(image.str(2)); url != "" {
			a.Avatar = url
			if image.num(1) == 2 {
				break
			}
		}
	}
	if a.session == "" || a.owner == "" {
		return nil, errors.New("myTeamSpeak 未返回会话")
	}
	key, err := derive("ts3Encryption", 32)
	if err != nil {
		return nil, err
	}
	itemKey, err := unwrap(key, reply.get(1))
	if err != nil {
		if cleanupErr := a.Logout(ctx); cleanupErr != nil {
			return nil, errors.Join(err, cleanupErr)
		}
		return nil, err
	}
	return a.unlock(itemKey)
}

// SessionData contains the cloud decryption key. Store it only in the OS keyring.
func (a *Account) SessionData() []byte {
	return message{}.text(1, a.session).text(2, a.owner).add(3, a.itemKey).
		text(4, a.Email).text(5, a.Name).text(6, a.Avatar).add(7, a.certificate).add(8, a.signedAvatar).add(9, a.voiceData)
}

func Resume(data []byte) (*Account, error) {
	m := message(data)
	if !m.valid() || m.str(1) == "" || m.str(2) == "" || len(m.get(3)) != 32 {
		return nil, errors.New("保存的登录信息损坏，请重新登录")
	}
	a := &Account{session: m.str(1), owner: m.str(2), Email: m.str(4), Name: m.str(5), Avatar: AvatarURL(m.str(6))}
	a.certificate, a.signedAvatar, a.voiceData = m.get(7), m.get(8), m.get(9)
	return a.unlock(m.get(3))
}

func (a *Account) unlock(itemKey []byte) (*Account, error) {
	block, err := aes.NewCipher(itemKey)
	if err != nil {
		return nil, err
	}
	a.block = block
	a.itemKey = itemKey
	localKey, err := hkdf.Key(sha512.New, itemKey, nil, "teamspeak-client/pending/"+a.owner, 32)
	if err != nil {
		return nil, err
	}
	local, err := aes.NewCipher(localKey)
	if err != nil {
		return nil, err
	}
	a.pending, err = cipher.NewGCMWithRandomNonce(local)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Older keyring sessions still support sync but need a new login for voice.
func (a *Account) HasVoiceIdentity() bool {
	return len(a.voiceData.get(4)) != 0
}

func (a *Account) voiceIdentity() (tsclient.MyTeamSpeakIdentity, error) {
	data := a.voiceData
	key := data.get(2)
	var private []byte
	if encrypted := key.get(1); len(encrypted) != 0 {
		// openBytes decrypts in place. Keep the saved envelope intact for reconnects.
		var err error
		frame := bytes.Clone(encrypted)
		private, err = a.openBytes(frame)
		if err != nil {
			clear(frame)
			return tsclient.MyTeamSpeakIdentity{}, err
		}
	} else {
		private = bytes.Clone(key.get(2))
	}
	return tsclient.MyTeamSpeakIdentity{
		ID: data.get(4), PublicKey: data.get(1), PrivateKey: private,
		CreationTime: bits.ReverseBytes64(data.num(3)), PublicSignature: data.get(5),
	}, nil
}

func (a *Account) VoiceOption() (tsclient.Option, error) {
	id, err := a.voiceIdentity()
	if err != nil {
		return nil, err
	}
	defer clear(id.PrivateKey)
	return tsclient.WithMyTeamSpeak(id), nil
}

func (a *Account) Logout(ctx context.Context) error {
	reply, err := call(ctx, "authentication", "deleteSession", message{}.text(1, a.session))
	if err != nil {
		return err
	}
	if code := reply.num(1); code != 204 && code != 103 {
		return fmt.Errorf("注销会话失败（%d）", code)
	}
	return nil
}

// The v2 key envelope puts the GCM tag before the nonce and ciphertext.
func unwrap(key, wrapped []byte) ([]byte, error) {
	if len(wrapped) != 61 || wrapped[0] != 2 {
		return nil, errors.New("账户缺少可用的同步密钥")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return gcm.Open(nil, wrapped[17:29], append(wrapped[29:61:61], wrapped[1:17]...), nil)
}

// Sync uses a little-endian AES counter, unlike cipher.NewCTR.
func (a *Account) crypt(iv, body []byte) {
	counter := [aes.BlockSize]byte(iv)
	var stream [aes.BlockSize]byte
	for len(body) > 0 {
		a.block.Encrypt(stream[:], counter[:])
		n := subtle.XORBytes(body, body, stream[:])
		body = body[n:]
		for i := range counter {
			counter[i]++
			if counter[i] != 0 {
				break
			}
		}
	}
}

func (a *Account) seal(plain message) []byte {
	digest := sha512.Sum512(plain)
	frame := make([]byte, aes.BlockSize+len(plain)+sha512.Size)
	rand.Read(frame[:aes.BlockSize])
	copy(frame[aes.BlockSize:], plain)
	end := aes.BlockSize + len(plain)
	copy(frame[end:], digest[:])
	a.crypt(frame[:aes.BlockSize], frame[aes.BlockSize:end])
	return frame
}

func (a *Account) open(frame []byte) (message, error) {
	plain, err := a.openBytes(frame)
	if err != nil {
		return nil, err
	}
	if !plain.valid() {
		return nil, errors.New("同步数据校验失败")
	}
	return plain, nil
}

func (a *Account) openBytes(frame []byte) (message, error) {
	if len(frame) <= aes.BlockSize+sha512.Size {
		return nil, errors.New("同步数据不完整")
	}
	end := len(frame) - sha512.Size
	plain := message(frame[aes.BlockSize:end:end])
	a.crypt(frame[:aes.BlockSize], plain)
	digest := sha512.Sum512(plain)
	if subtle.ConstantTimeCompare(digest[:], frame[end:]) != 1 {
		return nil, errors.New("同步数据校验失败")
	}
	return plain, nil
}

var avatarPath = regexp.MustCompile(`^(?:[0-9]+,)?(?:https://storage\.googleapis\.com/ts-sys-myts-avatars/)?([a-zA-Z0-9-]+/[0-9]+)$`)

// Only request pictures from the myTeamSpeak avatar bucket, never an arbitrary server-provided URL.
func AvatarURL(value string) string {
	match := avatarPath.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return ""
	}
	return "https://storage.googleapis.com/ts-sys-myts-avatars/" + match[1]
}
