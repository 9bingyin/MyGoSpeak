package live

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"mygospeak/internal/errutil"
)

type probeCache struct {
	mu    sync.Mutex
	calls map[string]*probeCall
}

type probeCall struct {
	done chan struct{}
	resp probeResp
	err  error
}

type probeFunc func(ctx context.Context, group string, ready func()) (probeResp, error)

// The empty group enumerates software and compiled backends. Each call owns its
// timeout; closing a settings page only cancels that page's wait.
func (p *probeCache) start(group string, run probeFunc) *probeCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	if call := p.calls[group]; call != nil {
		return call
	}
	if p.calls == nil {
		p.calls = make(map[string]*probeCall)
	}
	call := &probeCall{done: make(chan struct{})}
	p.calls[group] = call
	go func() {
		timeout := 4 * time.Second
		if group == "" {
			timeout = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		// A wedged driver may delay reaping even after Kill. Publish at
		// the deadline, but retry failures before the driver probe.
		var started atomic.Bool
		finish := func(resp probeResp, err error) {
			timedOut := ctx.Err() != nil
			if timedOut {
				resp, err = probeResp{}, ctx.Err()
			}
			call.resp, call.err = resp, err
			_, crashed := errors.AsType[*exec.ExitError](err)
			driverFailure := started.Load() && (timedOut || crashed)
			if err != nil && !driverFailure {
				p.mu.Lock()
				delete(p.calls, group)
				p.mu.Unlock()
			}
			close(call.done)
		}
		stop := context.AfterFunc(ctx, func() { finish(probeResp{}, ctx.Err()) })
		resp, err := run(ctx, group, func() {
			if ctx.Err() == nil {
				started.Store(true)
			}
		})
		if stop() {
			finish(resp, err)
		}
	}()
	return call
}

func (c *probeCall) wait(ctx context.Context) (probeResp, error) {
	select {
	case <-ctx.Done():
		return probeResp{}, ctx.Err()
	case <-c.done:
		return c.resp, c.err
	}
}

func (p *probeCache) probe(ctx context.Context, softwareOnly bool, run probeFunc) (CodecOptions, error) {
	if err := ctx.Err(); err != nil {
		return CodecOptions{}, err
	}
	enumeration := p.start("", run)
	base, err := enumeration.wait(ctx)
	if err != nil || softwareOnly || len(base.Groups) == 0 {
		return base.Options, err
	}
	calls := make([]*probeCall, len(base.Groups)+1)
	calls[len(base.Groups)] = enumeration
	for i, group := range base.Groups {
		calls[i] = p.start(group.Name, run)
	}
	var opts CodecOptions
	for _, call := range calls {
		resp, err := call.wait(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return CodecOptions{}, ctx.Err()
			}
			continue
		}
		for i, o := range resp.Options {
			opts[i].Encoders = append(opts[i].Encoders, o.Encoders...)
			opts[i].Decoders = append(opts[i].Decoders, o.Decoders...)
		}
	}
	var failures error
	for i, group := range base.Groups {
		err := calls[i].err
		if err == nil {
			continue
		}
		failures = errutil.Join(failures, err)
		for j, codec := range ReceiveCodecs {
			o := &opts[j]
			if len(o.Encoders) == 0 && slices.Contains(group.Encoders, codec) {
				o.EncoderErr = errutil.Join(o.EncoderErr, err)
			}
			if len(o.Decoders) == 0 && slices.Contains(group.Decoders, codec) {
				o.DecoderErr = errutil.Join(o.DecoderErr, err)
			}
		}
	}
	for _, o := range opts {
		if len(o.Encoders)+len(o.Decoders) != 0 {
			return opts, nil
		}
	}
	return opts, failures
}
