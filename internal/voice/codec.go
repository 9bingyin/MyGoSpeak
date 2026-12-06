package voice

import (
	"encoding/binary"
	"math"
)

func float32SliceToLEBytes(samples []float32, dst []byte) []byte {
	need := len(samples) * 4
	if cap(dst) < need {
		dst = make([]byte, need)
	}
	dst = dst[:need]
	for i, s := range samples {
		binary.LittleEndian.PutUint32(dst[i*4:], math.Float32bits(s))
	}
	return dst
}

func leBytesToFloat32Slice(src []byte, dst []float32) []float32 {
	n := len(src) / 4
	if cap(dst) < n {
		dst = make([]float32, n)
	}
	dst = dst[:n]
	for i := range n {
		dst[i] = math.Float32frombits(binary.LittleEndian.Uint32(src[i*4:]))
	}
	return dst
}

// rmsDBFS returns the root-mean-square level in dBFS for a normalized [-1, 1] frame.
func rmsDBFS(samples []float32) float64 {
	if len(samples) == 0 {
		return -120
	}
	var sum float64
	for _, s := range samples {
		v := float64(s)
		sum += v * v
	}
	rms := math.Sqrt(sum / float64(len(samples)))
	if rms <= 1e-6 {
		return -120
	}
	return 20 * math.Log10(rms)
}
