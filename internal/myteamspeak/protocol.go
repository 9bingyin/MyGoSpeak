package myteamspeak

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// Keep the original wire fields, including repeated and unknown settings, when editing an item.
type message []byte

func (m message) add(n protowire.Number, b []byte) message {
	return protowire.AppendBytes(protowire.AppendTag(m, n, protowire.BytesType), b)
}

func (m message) text(n protowire.Number, v string) message { return m.add(n, []byte(v)) }

func (m message) number(n protowire.Number, v uint64) message {
	return protowire.AppendVarint(protowire.AppendTag(m, n, protowire.VarintType), v)
}

func (m message) valid() bool {
	for len(m) > 0 {
		_, _, size := protowire.ConsumeField(m)
		if size < 0 {
			return false
		}
		m = m[size:]
	}
	return true
}

func (m message) all(n protowire.Number) []message {
	var values []message
	for len(m) > 0 {
		field, kind, size := protowire.ConsumeField(m)
		if size < 0 {
			return nil
		}
		if field == n && kind == protowire.BytesType {
			_, _, off := protowire.ConsumeTag(m)
			b, _ := protowire.ConsumeBytes(m[off:])
			values = append(values, b)
		}
		m = m[size:]
	}
	return values
}

func (m message) get(n protowire.Number) message {
	values := m.all(n)
	if len(values) == 0 {
		return nil
	}
	return values[len(values)-1]
}

func (m message) str(n protowire.Number) string { return string(m.get(n)) }

func (m message) num(n protowire.Number) uint64 {
	for len(m) > 0 {
		field, kind, size := protowire.ConsumeField(m)
		if size < 0 {
			return 0
		}
		if field == n && kind == protowire.VarintType {
			_, _, off := protowire.ConsumeTag(m)
			v, _ := protowire.ConsumeVarint(m[off:])
			return v
		}
		m = m[size:]
	}
	return 0
}

func (m message) patch(fields message) message {
	var result message
	for len(m) > 0 {
		n, _, size := protowire.ConsumeField(m)
		if size < 0 {
			return nil
		}
		replace := false
		for rest := fields; len(rest) > 0; {
			f, _, length := protowire.ConsumeField(rest)
			if f == n {
				replace = true
				break
			}
			rest = rest[length:]
		}
		if !replace {
			result = append(result, m[:size]...)
		}
		m = m[size:]
	}
	return append(result, fields...)
}

var ErrUnavailable = errors.New("暂时无法连接 myTeamSpeak，请稍后重试")

var client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func call(ctx context.Context, service, method string, request message) (message, error) {
	body := append([]byte{byte(len(method))}, method...)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://clientapi.myteamspeak.com/"+service, bytes.NewReader(append(body, request...)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/ts3cloud")
	req.Header.Set("Accept", "*/*")
	return requestMessage(req, method == "requestServerItems" || method == "getBadges" || method == "getSignedBadges")
}

func requestMessage(req *http.Request, retry bool) (message, error) {
	data, err := fetchMessage(req)
	if !retry || !errors.Is(err, ErrUnavailable) {
		return data, err
	}
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(time.Second):
	}
	next := req.Clone(req.Context())
	if req.GetBody != nil {
		next.Body, err = req.GetBody()
		if err != nil {
			return nil, err
		}
	}
	return fetchMessage(next)
}

func fetchMessage(req *http.Request) (message, error) {
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			var data message
			data, err = readMessage(resp.Body)
			if err == nil {
				return data, nil
			}
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, ErrUnavailable
		default:
			return nil, fmt.Errorf("myTeamSpeak HTTP %d", resp.StatusCode)
		}
	}
	if req.Context().Err() != nil {
		return nil, req.Context().Err()
	}
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	if _, ok := errors.AsType[net.Error](err); ok || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, ErrUnavailable
	}
	return nil, err
}

func readMessage(r io.Reader) (message, error) {
	const maxReply = 16 << 20
	data, err := io.ReadAll(io.LimitReader(r, maxReply+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReply || !message(data).valid() {
		return nil, errors.New("myTeamSpeak 响应格式错误")
	}
	return data, nil
}
