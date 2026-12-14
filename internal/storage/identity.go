package storage

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"

	"github.com/honeybbq/teamspeak-go/identity"

	"teamspeak-client/locales"
)

type Identity struct {
	ID       string
	Name     string
	Nickname string
	Default  bool
	Key      string
}

func NewIdentity(ctx context.Context, name, nickname string) (Identity, error) {
	id, err := identity.Generate(ctx, 8)
	if err != nil {
		return Identity{}, err
	}
	return Identity{ID: NewID(), Name: name, Nickname: nickname, Key: id.Export()}, nil
}

func (i Identity) Parse() (*identity.Identity, error) { return identity.Parse(i.Key) }

// TeamSpeak's INI and cloud records use the same masked, base64-encoded DER key.
const keyMask = "b9dfaa7bee6ac57ac7b65f1094a1c155e747327bc2fe5d51c512023fe54a280201004e90ad1daaae1075d53b7d571c30e063b5a62a4a017bb394833aa0983e6e"

type keyRecord struct {
	Flags asn1.BitString
	Size  int
	X, Y  *big.Int
	D     *big.Int `asn1:"optional"`
}

func maskDigest(data []byte) {
	tail, _, _ := bytes.Cut(data[sha1.Size:], []byte{0})
	hash := sha1.Sum(tail)
	subtle.XORBytes(data, data, hash[:])
}

func ParseKey(value string) (*identity.Identity, error) {
	if strings.Contains(value, ":") {
		return identity.Parse(value)
	}
	offset, encoded, ok := strings.Cut(value, "V")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !ok || len(raw) < sha1.Size {
		return nil, identity.ErrInvalidFormat
	}
	maskDigest(raw)
	subtle.XORBytes(raw, raw, []byte(keyMask[:100]))
	der, err := base64.StdEncoding.DecodeString(string(raw))
	if err != nil {
		return nil, identity.ErrInvalidFormat
	}
	var key keyRecord
	rest, err := asn1.Unmarshal(der, &key)
	if err != nil || len(rest) != 0 || key.Size != 32 || key.D == nil || key.D.Sign() <= 0 || key.D.BitLen() > 256 {
		return nil, identity.ErrInvalidFormat
	}
	id, err := identity.Parse(base64.StdEncoding.EncodeToString(key.D.FillBytes(make([]byte, 32))) + ":" + offset)
	if err != nil {
		return nil, identity.ErrInvalidFormat
	}
	pub, err := publicRecord(id)
	if err != nil || pub.X.Cmp(key.X) != 0 || pub.Y.Cmp(key.Y) != 0 {
		return nil, identity.ErrInvalidFormat
	}
	return id, nil
}

func publicRecord(id *identity.Identity) (keyRecord, error) {
	var record keyRecord
	pub, err := base64.StdEncoding.DecodeString(id.PublicKey())
	if err != nil {
		return record, err
	}
	_, err = asn1.Unmarshal(pub, &record)
	return record, err
}

func (i Identity) TeamSpeakKey() (string, error) {
	id, err := i.Parse()
	if err != nil {
		return "", err
	}
	key, err := publicRecord(id)
	if err != nil {
		return "", err
	}
	scalar, offset, _ := strings.Cut(id.Export(), ":")
	d, err := base64.StdEncoding.DecodeString(scalar)
	if err != nil {
		return "", err
	}
	key.D = new(big.Int).SetBytes(d)
	key.Flags = asn1.BitString{Bytes: []byte{128}, BitLength: 1}
	der, err := asn1.Marshal(key)
	if err != nil {
		return "", err
	}
	raw := []byte(base64.StdEncoding.EncodeToString(der))
	subtle.XORBytes(raw, raw, []byte(keyMask[:100]))
	maskDigest(raw)
	return offset + "V" + base64.StdEncoding.EncodeToString(raw), nil
}

func ImportIdentity(path string) (Identity, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Identity{}, err
	}
	result := Identity{ID: NewID(), Name: locales.ImportedIdentity()}
	value := strings.TrimSpace(string(data))
	for line := range strings.Lines(value) {
		key, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if plain, err := strconv.Unquote(v); err == nil {
			v = plain
		}
		switch strings.TrimSpace(key) {
		case "identity":
			value = v
		case "id":
			result.Name = v
		case "nickname":
			result.Nickname = v
		}
	}
	id, err := ParseKey(value)
	if err != nil {
		return Identity{}, err
	}
	result.Key = id.Export()
	return result, nil
}

func (i Identity) Export(path string) error {
	key, err := i.TeamSpeakKey()
	if err != nil {
		return err
	}
	data := fmt.Sprintf("[Identity]\r\nid=%q\r\nnickname=%q\r\nidentity=%q\r\n", i.Name, i.Nickname, key)
	return writeFileAtomic(path, []byte(data))
}
