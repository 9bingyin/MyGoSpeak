use opus2::{Application, Bitrate, Channels, Decoder, Encoder, packet};

use crate::error::AudioError;
use crate::mixer::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};

pub const MAX_OPUS_FRAME_BYTES: usize = 484;
const DEFAULT_BITRATE_BPS: i32 = 48_000;
pub const MAX_DECODED_SAMPLES: usize = 5_760; // max 120ms Opus frame at 48kHz

/// Reads the decoded sample count of an Opus packet at 48kHz without decoding it.
pub fn packet_sample_count(packet_bytes: &[u8]) -> usize {
    packet::get_nb_samples(packet_bytes, TARGET_SAMPLE_RATE)
        .ok()
        .filter(|&n| n > 0 && n <= MAX_DECODED_SAMPLES)
        .unwrap_or(FRAME_SAMPLES)
}

/// Wraps official libopus VoIP mono encoder tuned for TeamSpeak's 484-byte wire budget.
pub struct VoiceEncoder {
    inner: Encoder,
}

impl VoiceEncoder {
    pub fn new() -> Result<Self, AudioError> {
        let mut inner = Encoder::new(TARGET_SAMPLE_RATE, Channels::Mono, Application::Voip)
            .map_err(|e| AudioError::Codec(format!("create opus encoder: {e}")))?;
        inner
            .set_bitrate(Bitrate::Bits(DEFAULT_BITRATE_BPS))
            .map_err(|e| AudioError::Codec(format!("set opus bitrate: {e}")))?;
        inner
            .set_vbr_constraint(true)
            .map_err(|e| AudioError::Codec(format!("set opus cvbr: {e}")))?;
        inner
            .set_inband_fec(true)
            .map_err(|e| AudioError::Codec(format!("set opus inband fec: {e}")))?;
        inner
            .set_packet_loss_perc(5)
            .map_err(|e| AudioError::Codec(format!("set opus packet loss perc: {e}")))?;
        Ok(Self { inner })
    }

    /// Encodes one 20ms mono f32 frame into `out` (clamped to `MAX_OPUS_FRAME_BYTES`).
    pub fn encode_frame(&mut self, pcm: &[f32], out: &mut [u8]) -> Result<usize, AudioError> {
        if pcm.len() != FRAME_SAMPLES {
            return Err(AudioError::InvalidBuffer(format!(
                "expected {FRAME_SAMPLES} samples for opus encode, got {}",
                pcm.len()
            )));
        }
        let budget = out.len().min(MAX_OPUS_FRAME_BYTES);
        self.inner
            .encode_float(pcm, &mut out[..budget])
            .map_err(|e| AudioError::Codec(format!("opus encode: {e}")))
    }

    pub fn reset(&mut self) {
        let _ = self.inner.reset_state();
    }
}

/// Per-speaker official libopus mono decoder supporting normal decode, in-band FEC, and PLC.
pub struct VoiceDecoder {
    inner: Decoder,
    scratch: Vec<f32>,
}

impl VoiceDecoder {
    pub fn new() -> Result<Self, AudioError> {
        let inner = Decoder::new(TARGET_SAMPLE_RATE, Channels::Mono)
            .map_err(|e| AudioError::Codec(format!("create opus decoder: {e}")))?;
        Ok(Self {
            inner,
            scratch: vec![0.0; MAX_DECODED_SAMPLES],
        })
    }

    /// Decodes a real Opus packet (mono or stereo downmixed to mono by libopus).
    pub fn decode_packet(&mut self, packet: &[u8]) -> Result<&mut [f32], AudioError> {
        let n = self
            .inner
            .decode_float(packet, &mut self.scratch, false)
            .map_err(|e| AudioError::Codec(format!("opus decode: {e}")))?;
        Ok(&mut self.scratch[..n])
    }

    /// Recovers a missing frame using in-band FEC carried inside the subsequent packet.
    /// Falls back internally in libopus to PLC if `next_packet` carries no LBRR data.
    pub fn decode_fec(
        &mut self,
        next_packet: &[u8],
        expected_samples: usize,
    ) -> Result<&mut [f32], AudioError> {
        let target = expected_samples.clamp(120, MAX_DECODED_SAMPLES);
        let n = self
            .inner
            .decode_float(next_packet, &mut self.scratch[..target], true)
            .map_err(|e| AudioError::Codec(format!("opus fec decode: {e}")))?;
        Ok(&mut self.scratch[..n])
    }

    /// Synthesizes one concealed frame of `expected_samples` via libopus PLC.
    pub fn decode_plc(&mut self, expected_samples: usize) -> Result<&mut [f32], AudioError> {
        let target = expected_samples.clamp(120, MAX_DECODED_SAMPLES);
        let n = self
            .inner
            .decode_float(&[], &mut self.scratch[..target], false)
            .map_err(|e| AudioError::Codec(format!("opus plc decode: {e}")))?;
        Ok(&mut self.scratch[..n])
    }

    pub fn reset(&mut self) {
        let _ = self.inner.reset_state();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn opus_roundtrip_fec_and_plc_produce_valid_audio() {
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut dec = VoiceDecoder::new().unwrap_or_else(|e| panic!("{e}"));

        let pcm: Vec<f32> = (0..FRAME_SAMPLES)
            .map(|i| {
                0.35 * (2.0 * std::f32::consts::PI * 330.0 * i as f32 / TARGET_SAMPLE_RATE as f32)
                    .sin()
            })
            .collect();

        let mut pkt1 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n1 = enc
            .encode_frame(&pcm, &mut pkt1)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(n1 > 0 && n1 <= MAX_OPUS_FRAME_BYTES);
        assert_eq!(packet_sample_count(&pkt1[..n1]), FRAME_SAMPLES);

        let mut pkt2 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n2 = enc
            .encode_frame(&pcm, &mut pkt2)
            .unwrap_or_else(|e| panic!("{e}"));

        let decoded = dec
            .decode_packet(&pkt1[..n1])
            .unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(decoded.len(), FRAME_SAMPLES);
        assert!(decoded.iter().all(|s| s.is_finite()));

        let fec = dec
            .decode_fec(&pkt2[..n2], FRAME_SAMPLES)
            .unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(fec.len(), FRAME_SAMPLES);
        assert!(fec.iter().all(|s| s.is_finite()));

        let plc = dec
            .decode_plc(FRAME_SAMPLES)
            .unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(plc.len(), FRAME_SAMPLES);
        assert!(plc.iter().all(|s| s.is_finite()));
    }
}
