package live

import (
	"bytes"
	"math/rand/v2"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/rtp/codecs/av1/obu"
	"github.com/pion/rtp/codecs/vp9"
)

const (
	videoClockRate  = 90000
	audioClockRate  = 48000
	videoRTPMTU     = 1150
	audioRTPMTU     = 1200
	maxFrameBytes   = 16 << 20
	maxFramePackets = 16384
)

type videoPacketizer struct {
	payloader  rtp.Payloader
	seq        uint16
	ssrc       uint32
	basePTS    int64
	hasBasePTS bool
	baseTS     uint32
}

func newVideoPacketizer(codec string) *videoPacketizer {
	var pay rtp.Payloader
	switch codec {
	case HEVC:
		pay = &codecs.H265Payloader{}
	case AV1:
		pay = &codecs.AV1Payloader{}
	default:
		pay = &codecs.H264Payloader{}
	}
	return &videoPacketizer{
		payloader: pay,
		seq:       uint16(rand.Uint32()),
		ssrc:      rand.Uint32(),
		baseTS:    rand.Uint32(),
	}
}

func (p *videoPacketizer) packetize(accessUnit []byte, ptsUs int64) []*rtp.Packet {
	if len(accessUnit) == 0 {
		return nil
	}
	if !p.hasBasePTS {
		p.basePTS = ptsUs
		p.hasBasePTS = true
	}
	deltaUs := max(int64(0), ptsUs-p.basePTS)
	ts := p.baseTS + uint32((deltaUs*videoClockRate)/1_000_000)

	payloads := p.payloader.Payload(videoRTPMTU, accessUnit)
	if len(payloads) == 0 {
		return nil
	}
	out := make([]*rtp.Packet, len(payloads))
	for i, pl := range payloads {
		p.seq++
		out[i] = &rtp.Packet{
			Version:        2,
			Marker:         i == len(payloads)-1,
			SequenceNumber: p.seq,
			Timestamp:      ts,
			SSRC:           p.ssrc,
			Payload:        pl,
		}
	}
	return out
}

type opusPacketizer struct {
	seq  uint16
	ts   uint32
	ssrc uint32
}

func newOpusPacketizer() *opusPacketizer {
	return &opusPacketizer{
		seq:  uint16(rand.Uint32()),
		ts:   rand.Uint32(),
		ssrc: rand.Uint32(),
	}
}

func (p *opusPacketizer) packetize(opusData []byte, samples int) *rtp.Packet {
	if len(opusData) == 0 || len(opusData) > audioRTPMTU {
		return nil
	}
	p.seq++
	pkt := &rtp.Packet{
		Version:        2,
		SequenceNumber: p.seq,
		Timestamp:      p.ts,
		SSRC:           p.ssrc,
		Payload:        opusData,
	}
	if samples <= 0 {
		samples = 960
	}
	p.ts += uint32(samples)
	return pkt
}

type rtpEntry struct {
	pkt      *rtp.Packet
	received time.Time
}

// videoReassembler reorders incoming RTP packets with a small jitter window so
// WebRTC NACK/RTX can repair packet loss, then depacketizes complete access units.
type videoReassembler struct {
	codec                    string
	depacketizer             rtp.Depacketizer
	buf                      map[uint16]rtpEntry
	nextSeq                  uint16
	started                  bool
	needKey                  bool
	headers                  parameterSets
	ticks                    int64
	lastTS                   uint32
	frameTS                  uint32
	vp9SID                   uint8
	frameStarted             time.Time
	frameBytes, framePackets int
	discard                  bool
	frameData                []byte
	maxWait                  time.Duration
}

func newVideoReassembler(codec string) *videoReassembler {
	return &videoReassembler{codec: codec, buf: make(map[uint16]rtpEntry, 128), needKey: true, maxWait: 120 * time.Millisecond}
}

// Depacketizers keep unfinished fragments internally. Never carry them into another access unit.
func (r *videoReassembler) beginFrame(ts uint32, now time.Time) {
	r.frameTS, r.frameStarted = ts, now
	r.frameBytes, r.framePackets = 0, 0
	r.frameData = nil
	r.discard = false
	switch r.codec {
	case HEVC:
		r.depacketizer = &codecs.H265Depacketizer{}
	case AV1:
		r.depacketizer = &codecs.AV1Depacketizer{}
	case VP8:
		r.depacketizer = &codecs.VP8Packet{}
	case VP9:
		r.depacketizer = &codecs.VP9Packet{}
	default:
		r.depacketizer = &codecs.H264Packet{}
	}
}

func (r *videoReassembler) dropFrame() {
	r.frameData, r.depacketizer = nil, nil
	r.discard, r.needKey = true, true
}

type assembledFrame struct {
	data     []byte
	ptsUs    int64
	keyframe bool
}

func seqDiff(a, b uint16) int16 {
	return int16(a - b)
}

func (r *videoReassembler) push(pkt *rtp.Packet, now time.Time) (frames []assembledFrame, requestPLI bool) {
	if pkt == nil || len(pkt.Payload) == 0 {
		return nil, false
	}
	if !r.started {
		r.nextSeq = pkt.SequenceNumber
		r.lastTS = pkt.Timestamp
		r.started = true
	} else if seqDiff(pkt.SequenceNumber, r.nextSeq) < 0 {
		return nil, false
	}
	if len(r.buf) > 512 {
		clear(r.buf)
		r.dropFrame()
		r.nextSeq = pkt.SequenceNumber
		requestPLI = true
	}
	r.buf[pkt.SequenceNumber] = rtpEntry{pkt: pkt, received: now}

	// If nextSeq is missing and we have buffered packets older than maxWait, skip the gap.
	if _, ok := r.buf[r.nextSeq]; !ok {
		var oldest time.Time
		var earliestSeq uint16
		first := true
		for seq, e := range r.buf {
			if first || seqDiff(seq, earliestSeq) < 0 {
				earliestSeq = seq
				first = false
			}
			if oldest.IsZero() || e.received.Before(oldest) {
				oldest = e.received
			}
		}
		if !first && !oldest.IsZero() && now.Sub(oldest) >= r.maxWait {
			r.nextSeq = earliestSeq
			r.dropFrame()
			requestPLI = true
		}
	}

	for {
		entry, ok := r.buf[r.nextSeq]
		if !ok {
			break
		}
		delete(r.buf, r.nextSeq)
		r.nextSeq++

		p := entry.pkt
		if r.frameStarted.IsZero() || p.Timestamp != r.frameTS {
			if !r.frameStarted.IsZero() && !r.discard {
				r.needKey, requestPLI = true, true
			}
			r.beginFrame(p.Timestamp, now)
		}
		if r.discard {
			continue
		}
		r.frameBytes += len(p.Payload)
		r.framePackets++
		if r.frameBytes > maxFrameBytes || r.framePackets > maxFramePackets || now.Sub(r.frameStarted) > 2*time.Second || (r.framePackets == 1 && !r.depacketizer.IsPartitionHead(p.Payload)) {
			r.dropFrame()
			requestPLI = true
			continue
		}
		if vp, ok := r.depacketizer.(*codecs.VP9Packet); ok {
			// Pion appends references and scalability metadata on each Unmarshal.
			*vp = codecs.VP9Packet{}
		}
		chunk, err := r.depacketizer.Unmarshal(p.Payload)
		if err != nil || len(r.frameData)+len(chunk) > maxFrameBytes {
			r.dropFrame()
			requestPLI = true
			continue
		}
		switch vp := r.depacketizer.(type) {
		case *codecs.VP8Packet:
			if r.framePackets == 1 && vp.PID != 0 {
				r.dropFrame()
				requestPLI = true
				continue
			}
		case *codecs.VP9Packet:
			// A forwarder may send only an independent nonzero spatial layer.
			// Never concatenate layers sharing the same RTP timestamp.
			if r.framePackets == 1 {
				if vp.D {
					r.dropFrame()
					requestPLI = true
					continue
				}
				r.vp9SID = vp.SID
			}
			if vp.SID != r.vp9SID {
				chunk = nil
			}
		}
		r.frameData = append(r.frameData, chunk...)
		if p.Marker {
			data, key := r.headers.prepare(r.codec, r.frameData)
			if len(data) == 0 {
				r.needKey = true
			} else if key {
				r.needKey = false
			}
			if r.needKey {
				requestPLI = true
			} else {
				r.ticks += int64(int32(p.Timestamp - r.lastTS))
				r.lastTS = p.Timestamp
				frames = append(frames, assembledFrame{data: data, ptsUs: r.ticks * 1_000_000 / videoClockRate, keyframe: key})
			}
			r.frameData, r.depacketizer = nil, nil
			r.frameStarted = time.Time{}
		}
	}
	return frames, requestPLI
}

// Parameter sets may arrive in a separate access unit. Replay them on random
// access so a new decoder never depends on packets sent to its predecessor.
type parameterSets struct {
	headers      [3][]byte
	reducedStill bool
}

func (sets *parameterSets) prepare(codec string, data []byte) ([]byte, bool) {
	switch codec {
	case AV1:
		return sets.prepareAV1(data)
	case VP8:
		if len(data) < 3 {
			return nil, false
		}
		key := data[0]&1 == 0
		if key && (len(data) < 10 || !bytes.Equal(data[3:6], []byte{0x9d, 0x01, 0x2a})) {
			return nil, false
		}
		return data, key
	case VP9:
		var h vp9.Header
		if h.Unmarshal(data) != nil {
			return nil, false
		}
		return data, !h.ShowExistingFrame && !h.NonKeyFrame
	}
	count := 2
	if codec == HEVC {
		count = 3
	}
	var present int
	var key bool
	for nal := range bytes.SplitSeq(data, []byte{0, 0, 1}) {
		if len(nal) == 0 {
			continue
		}
		typ := int(nal[0] & 31)
		index := typ - 7
		if codec == HEVC {
			if len(nal) < 2 {
				continue
			}
			typ = int(nal[0] >> 1 & 63)
			index = typ - 32
			key = key || typ >= 16 && typ <= 21
		} else {
			key = key || typ == 5
		}
		if index >= 0 && index < count {
			if len(nal) > 65535 {
				return nil, false
			}
			sets.headers[index] = append(sets.headers[index][:0], nal...)
			present |= 1 << index
		}
	}
	if !key || present == (1<<count)-1 {
		return data, key
	}
	var prefix []byte
	for _, nal := range sets.headers[:count] {
		if len(nal) == 0 {
			return nil, false
		}
		prefix = append(prefix, 0, 0, 0, 1)
		prefix = append(prefix, nal...)
	}
	return append(prefix, data...), true
}

func (sets *parameterSets) prepareAV1(unit []byte) ([]byte, bool) {
	data := unit
	var hasParams bool
	for len(data) > 0 {
		start := data
		h, err := obu.ParseOBUHeader(data)
		if err != nil {
			return nil, false
		}
		data = data[h.Size():]
		size := uint(len(data))
		if h.HasSizeField {
			n, used, err := obu.ReadLeb128(data)
			if err != nil || used > uint(len(data)) || n > uint(len(data))-used {
				return nil, false
			}
			data = data[used:]
			size = n
		}
		if size > 0 {
			switch h.Type {
			case obu.OBUSequenceHeader:
				if size > 65535 || !h.HasSizeField {
					return nil, false
				}
				hasParams = true
				sets.headers[0] = append(sets.headers[0][:0], start[:len(start)-len(data)+int(size)]...)
				sets.reducedStill = data[0]&0x08 != 0
			case obu.OBUFrameHeader, obu.OBUFrame:
				// Reduced still picture, or show_existing_frame=0 and frame_type=KEY_FRAME.
				if len(sets.headers[0]) == 0 {
					return nil, false
				}
				if !sets.reducedStill && data[0]&0xe0 != 0 {
					return unit, false
				}
				if !hasParams {
					unit = append(bytes.Clone(sets.headers[0]), unit...)
				}
				return unit, true
			}
		}
		data = data[size:]
	}
	return unit, false
}
