package live

import (
	"bytes"
	"os"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/egoist/mygo/native"

	"mygospeak/internal/liveengine"
)

type recoveryEngine struct {
	liveengine.Engine
	opens []liveengine.LiveAudioConfig
	first liveengine.LiveAudio
}

func (e *recoveryEngine) OpenLiveAudio(cfg liveengine.LiveAudioConfig) (liveengine.LiveAudio, error) {
	e.opens = append(e.opens, cfg)
	if len(e.opens) == 1 {
		if e.first == nil {
			return nil, os.ErrNotExist
		}
		return e.first, nil
	}
	return &recoveryStream{}, nil
}

type recoveryStream struct {
	testLiveAudio
	fail    bool
	partial bool
}

func (s *recoveryStream) NextPacket(timeout int, _ *native.Buffer) (liveengine.OpusPacketInfo, error) {
	if s.fail {
		return liveengine.OpusPacketInfo{}, os.ErrClosed
	}
	if s.partial {
		s.partial = false
		return liveengine.OpusPacketInfo{Size: 1, Samples: 960, SourceError: "missing app"}, nil
	}
	time.Sleep(time.Duration(timeout) * time.Millisecond)
	return liveengine.OpusPacketInfo{Size: 1, Samples: 960}, nil
}

func TestAudioRecovery(t *testing.T) {
	apps := AudioMix{IDs: []string{"a", "b"}, Gains: []float64{1, 0.5}, Volume: 1}
	for _, tc := range []struct {
		name    string
		mix     AudioMix
		first   liveengine.LiveAudio
		failure string
	}{
		{"explicit open", apps, nil, os.ErrNotExist.Error()},
		{"partial mix", apps, &recoveryStream{partial: true}, "missing app"},
		{"system read", AudioMix{System: true}, &recoveryStream{fail: true}, os.ErrClosed.Error()},
		{"dynamic open", AudioMix{Dynamic: true}, nil, os.ErrNotExist.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var output bytes.Buffer
				eng := &recoveryEngine{first: tc.first}
				p := workerPublisher{eng: eng, out: newIPCWriter(&output), stopAll: func() { t.Error("video stopped") }}
				p.req.Audio, p.req.Settings.AudioKbps, p.req.ExcludePID = tc.mix, 128, 42
				p.startAudio()
				defer p.closeAudio()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				if !tc.mix.System && !tc.mix.Dynamic {
					if len(eng.opens) != 1 || !p.audioFailed.Load() {
						t.Fatal("explicit capture switched or cleared failure without an update")
					}
					if err := p.update(publishUpdate{Settings: p.req.Settings, Audio: tc.mix}); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second)
				}
				p.closeAudio()
				want := liveengine.LiveAudioConfig{Apps: tc.mix.IDs, Gains: tc.mix.Gains, MasterGain: tc.mix.Volume, BitrateKbps: 128}
				if tc.mix.System {
					want.SystemExcludePID = 42
				}
				if tc.mix.Dynamic {
					want.DiscoverPID = 42
				}
				if !reflect.DeepEqual(eng.opens, []liveengine.LiveAudioConfig{want, want}) {
					t.Fatalf("capture changed on retry: %+v", eng.opens)
				}
				in := newIPCReader(&output)
				var statuses []string
				var packets int
				for output.Len() > 0 || in.r.Buffered() > 0 {
					kind, payload, err := in.recv()
					if err != nil {
						t.Fatal(err)
					}
					switch kind {
					case msgAudioStatus:
						statuses = append(statuses, string(payload))
					case msgEncodedAudio:
						packets++
					case msgPublishUpdated:
						if len(payload) != 0 {
							t.Fatalf("settings rejected: %s", payload)
						}
						if tc.first != nil && packets == 0 {
							t.Fatal("healthy source stopped")
						}
					default:
						t.Fatalf("unexpected IPC: %d", kind)
					}
				}
				if packets == 0 || !slices.Equal(statuses, []string{tc.failure, ""}) {
					t.Fatalf("packets=%d statuses=%q", packets, statuses)
				}
			})
		})
	}
}
