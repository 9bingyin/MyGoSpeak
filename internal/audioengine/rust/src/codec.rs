use opus2::{Application, Bitrate, Channels, Decoder, Encoder};

use crate::error::AudioError;
use crate::mixer::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};

pub const MAX_OPUS_FRAME_BYTES: usize = 484;
const DEFAULT_BITRATE_BPS: i32 = 48_000;
const MAX_DECODED_SAMPLES: usize = 5_760; // max 120ms Opus frame at 48kHz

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

/// Per-speaker official libopus mono decoder with built-in packet-loss concealment (PLC).
pub struct VoiceDecoder {
    inner: Decoder,
    scratch: Vec<f32>,
    last_seq: Option<u16>,
}

impl VoiceDecoder {
    pub fn new() -> Result<Self, AudioError> {
        let inner = Decoder::new(TARGET_SAMPLE_RATE, Channels::Mono)
            .map_err(|e| AudioError::Codec(format!("create opus decoder: {e}")))?;
        Ok(Self {
            inner,
            scratch: vec![0.0; MAX_DECODED_SAMPLES],
            last_seq: None,
        })
    }

    pub fn reset_sequence(&mut self) {
        self.last_seq = None;
    }

    /// Computes how many packets were lost between `last_seq` and `seq` (capped at 3 frames = 60ms).
    pub fn lost_frame_count(&self, seq: u16) -> usize {
        let Some(prev) = self.last_seq else {
            return 0;
        };
        let delta = seq.wrapping_sub(prev) as i16;
        if delta <= 1 {
            return 0;
        }
        usize::from((delta - 1).min(3) as u16)
    }

    /// Synthesizes one concealed 20ms frame via libopus PLC into an internal scratch buffer.
    pub fn decode_plc(&mut self) -> Result<&mut [f32], AudioError> {
        let n = self
            .inner
            .decode_float(&[], &mut self.scratch[..FRAME_SAMPLES], false)
            .map_err(|e| AudioError::Codec(format!("opus plc decode: {e}")))?;
        Ok(&mut self.scratch[..n])
    }

    /// Decodes a real Opus packet (mono or stereo downmixed to mono by libopus) and advances `last_seq`.
    pub fn decode_packet(&mut self, seq: u16, packet: &[u8]) -> Result<&mut [f32], AudioError> {
        self.last_seq = Some(seq);
        let n = self
            .inner
            .decode_float(packet, &mut self.scratch, false)
            .map_err(|e| AudioError::Codec(format!("opus decode: {e}")))?;
        Ok(&mut self.scratch[..n])
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn opus_roundtrip_and_plc_produce_valid_audio() {
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut dec = VoiceDecoder::new().unwrap_or_else(|e| panic!("{e}"));

        let pcm: Vec<f32> = (0..FRAME_SAMPLES)
            .map(|i| {
                0.35 * (2.0 * std::f32::consts::PI * 330.0 * i as f32 / TARGET_SAMPLE_RATE as f32)
                    .sin()
            })
            .collect();

        let mut pkt = [0u8; MAX_OPUS_FRAME_BYTES];
        let len = enc
            .encode_frame(&pcm, &mut pkt)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(len > 0 && len <= MAX_OPUS_FRAME_BYTES);

        let decoded = dec
            .decode_packet(10, &pkt[..len])
            .unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(decoded.len(), FRAME_SAMPLES);
        assert!(decoded.iter().all(|s| s.is_finite()));

        // Verify sequence gap detection and PLC synthesis.
        assert_eq!(dec.lost_frame_count(13), 2);
        let plc = dec.decode_plc().unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(plc.len(), FRAME_SAMPLES);
        assert!(plc.iter().all(|s| s.is_finite()));
    }
}
