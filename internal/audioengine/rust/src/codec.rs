use opus2::{Application, Bitrate, Channels, Decoder, Encoder, Signal, packet};

use crate::dsp::TARGET_SAMPLE_RATE;
use crate::error::AudioError;

/// Maximum outgoing Opus frame payload allowed by TeamSpeak's voice protocol.
pub const MAX_OPUS_FRAME_BYTES: usize = 484;
/// Opus specification maximum frame length at 48kHz (120ms).
pub const MAX_DECODED_SAMPLES: usize = 5_760;
const MIN_DECODED_SAMPLES: usize = 120; // Opus specification minimum frame length at 48kHz (2.5ms)

pub fn has_fec(packet: &[u8]) -> bool {
    // CELT has no LBRR. Each SILK channel starts with one VAD bit per
    // 20 ms frame (at least one), followed by its LBRR flag (RFC 6716 §4.2.3).
    if packet.first().is_none_or(|toc| toc & 0x80 != 0) {
        return false;
    }
    let Ok(parsed) = packet::parse(packet) else {
        return false;
    };
    let Some(header) = parsed.frames.first().and_then(|frame| frame.first()) else {
        return false;
    };
    let Ok(samples) = packet::get_samples_per_frame(packet, TARGET_SAMPLE_RATE) else {
        return false;
    };
    let vad_bits = (samples / crate::dsp::FRAME_SAMPLES).max(1);
    let left = 0x80 >> vad_bits;
    let right = if parsed.toc & 0x04 != 0 {
        left >> (vad_bits + 1)
    } else {
        0
    };
    header & (left | right) != 0
}

/// Reads the decoded sample count of an Opus packet at 48kHz without decoding it.
pub fn packet_sample_count(packet_bytes: &[u8]) -> Result<usize, AudioError> {
    let n = packet::get_nb_samples(packet_bytes, TARGET_SAMPLE_RATE)?;
    if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&n) {
        return Err(AudioError::InvalidPacket);
    }
    Ok(n)
}

/// One Opus encoder per source format, bounded by the TeamSpeak wire budget.
pub struct VoiceEncoder(Encoder);

impl VoiceEncoder {
    pub fn new() -> Result<Self, AudioError> {
        let mut inner = Encoder::new(TARGET_SAMPLE_RATE, Channels::Mono, Application::Voip)?;
        inner.set_inband_fec(true)?;
        inner.set_packet_loss_perc(5)?;
        inner.set_signal(Signal::Voice)?;
        Ok(Self(inner))
    }

    pub fn music() -> Result<Self, AudioError> {
        let mut inner = Encoder::new(TARGET_SAMPLE_RATE, Channels::Stereo, Application::Audio)?;
        inner.set_signal(Signal::Music)?;
        inner.set_force_channels(Some(Channels::Stereo))?;
        inner.set_bitrate(Bitrate::Bits(64_000))?;
        Ok(Self(inner))
    }

    pub fn encode_frame(&mut self, pcm: &[f32], out: &mut [u8]) -> Result<usize, AudioError> {
        let budget = out.len().min(MAX_OPUS_FRAME_BYTES);
        Ok(self.0.encode_float(pcm, &mut out[..budget])?)
    }

    pub fn reset(&mut self) -> Result<(), AudioError> {
        self.0.reset_state()?;
        Ok(())
    }
}

/// Per-speaker decoder. Opus returns frame counts per channel, PCM is interleaved.
pub struct VoiceDecoder {
    inner: Decoder,
    scratch: Vec<f32>,
    pub channels: Channels,
}

impl VoiceDecoder {
    pub fn new(channels: Channels) -> Result<Self, AudioError> {
        let inner = Decoder::new(TARGET_SAMPLE_RATE, channels)?;
        Ok(Self {
            inner,
            channels,
            scratch: vec![0.0; MAX_DECODED_SAMPLES * channels as usize],
        })
    }

    /// Decodes a real Opus packet.
    pub fn decode_packet(&mut self, packet_bytes: &[u8]) -> Result<&mut [f32], AudioError> {
        let n = self
            .inner
            .decode_float(packet_bytes, &mut self.scratch, false)?;
        Ok(&mut self.scratch[..n * self.channels as usize])
    }

    /// Recovers a missing frame using in-band FEC carried inside the subsequent packet.
    /// Falls back internally in libopus to PLC if `next_packet` carries no LBRR data.
    pub fn decode_fec(
        &mut self,
        next_packet: &[u8],
        expected_samples: usize,
    ) -> Result<&mut [f32], AudioError> {
        if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&expected_samples) {
            return Err(AudioError::InvalidPacket);
        }
        let n = self.inner.decode_float(
            next_packet,
            &mut self.scratch[..expected_samples * self.channels as usize],
            true,
        )?;
        Ok(&mut self.scratch[..n * self.channels as usize])
    }

    /// Synthesizes one concealed frame of `expected_samples` via libopus PLC.
    pub fn decode_plc(&mut self, expected_samples: usize) -> Result<&mut [f32], AudioError> {
        if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&expected_samples) {
            return Err(AudioError::InvalidPacket);
        }
        let n = self.inner.decode_float(
            &[],
            &mut self.scratch[..expected_samples * self.channels as usize],
            false,
        )?;
        Ok(&mut self.scratch[..n * self.channels as usize])
    }

    pub fn reset(&mut self) -> Result<(), AudioError> {
        self.inner.reset_state()?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::dsp::FRAME_SAMPLES;

    #[test]
    fn opus_roundtrip_fec_and_plc_produce_valid_audio() -> Result<(), AudioError> {
        let mut enc = VoiceEncoder::new()?;
        let mut dec = VoiceDecoder::new(Channels::Mono)?;

        let mut pcm = [0.0f32; FRAME_SAMPLES];
        for (i, s) in pcm.iter_mut().enumerate() {
            *s = 0.35
                * (2.0 * std::f32::consts::PI * 330.0 * i as f32 / TARGET_SAMPLE_RATE as f32).sin();
        }

        let mut pkt1 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n1 = enc.encode_frame(&pcm, &mut pkt1)?;
        assert!(n1 > 0 && n1 <= MAX_OPUS_FRAME_BYTES);
        assert_eq!(packet_sample_count(&pkt1[..n1])?, FRAME_SAMPLES);

        let mut pkt2 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n2 = enc.encode_frame(&pcm, &mut pkt2)?;

        let decoded = dec.decode_packet(&pkt1[..n1])?;
        assert_eq!(decoded.len(), FRAME_SAMPLES);
        assert!(decoded.iter().all(|s| s.is_finite()));

        let fec = dec.decode_fec(&pkt2[..n2], FRAME_SAMPLES)?;
        assert_eq!(fec.len(), FRAME_SAMPLES);
        assert!(fec.iter().all(|s| s.is_finite()));

        let plc = dec.decode_plc(FRAME_SAMPLES)?;
        assert_eq!(plc.len(), FRAME_SAMPLES);
        assert!(plc.iter().all(|s| s.is_finite()));
        Ok(())
    }
}
