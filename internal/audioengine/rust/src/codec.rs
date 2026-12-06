use opus2::{Application, Bitrate, Channels, Decoder, Encoder, Signal, packet};

use crate::dsp::{FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::error::AudioError;

/// Maximum outgoing Opus frame payload allowed by TeamSpeak's voice protocol.
pub const MAX_OPUS_FRAME_BYTES: usize = 484;
/// Opus specification maximum frame length at 48kHz (120ms).
pub const MAX_DECODED_SAMPLES: usize = 5_760;
const MIN_DECODED_SAMPLES: usize = 120; // Opus specification minimum frame length at 48kHz (2.5ms)

/// Reads the decoded sample count of an Opus packet at 48kHz without decoding it.
pub fn packet_sample_count(packet_bytes: &[u8]) -> Result<usize, AudioError> {
    let n = packet::get_nb_samples(packet_bytes, TARGET_SAMPLE_RATE)?;
    if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&n) {
        return Err(AudioError::InvalidPacket);
    }
    Ok(n)
}

/// Wraps official libopus VoIP mono encoder tuned for TeamSpeak's 484-byte wire budget.
pub struct VoiceEncoder {
    inner: Encoder,
    music_mode: bool,
}

impl VoiceEncoder {
    pub fn new() -> Result<Self, AudioError> {
        let mut inner = Encoder::new(TARGET_SAMPLE_RATE, Channels::Mono, Application::Voip)?;
        // libopus only emits LBRR in-band FEC frames when both inband_fec is enabled
        // and expected packet loss percentage is > 0.
        inner.set_inband_fec(true)?;
        inner.set_packet_loss_perc(5)?;
        let mut enc = Self {
            inner,
            music_mode: false,
        };
        enc.apply_mode(false)?;
        Ok(enc)
    }

    fn apply_mode(&mut self, music: bool) -> Result<(), AudioError> {
        if music {
            self.inner.set_signal(Signal::Music)?;
            self.inner.set_bitrate(Bitrate::Bits(64_000))?;
        } else {
            self.inner.set_signal(Signal::Voice)?;
            self.inner.set_bitrate(Bitrate::Auto)?;
        }
        Ok(())
    }

    /// Switches between speech-tuned VoIP coding and higher-bitrate music coding when sharing app audio.
    pub fn set_music_mode(&mut self, music: bool) -> Result<(), AudioError> {
        if self.music_mode == music {
            return Ok(());
        }
        self.apply_mode(music)?;
        self.music_mode = music;
        Ok(())
    }

    #[cfg(test)]
    pub fn is_music_mode(&self) -> bool {
        self.music_mode
    }

    /// Encodes one 20ms mono f32 frame into `out` (within TeamSpeak's 484-byte payload budget).
    pub fn encode_frame(
        &mut self,
        pcm: &[f32; FRAME_SAMPLES],
        out: &mut [u8],
    ) -> Result<usize, AudioError> {
        let budget = out.len().min(MAX_OPUS_FRAME_BYTES);
        Ok(self.inner.encode_float(pcm, &mut out[..budget])?)
    }

    pub fn reset(&mut self) -> Result<(), AudioError> {
        self.inner.reset_state()?;
        Ok(())
    }
}

/// Per-speaker official libopus mono decoder supporting normal decode, in-band FEC, and PLC.
pub struct VoiceDecoder {
    inner: Decoder,
    scratch: Vec<f32>,
}

impl VoiceDecoder {
    pub fn new() -> Result<Self, AudioError> {
        let inner = Decoder::new(TARGET_SAMPLE_RATE, Channels::Mono)?;
        Ok(Self {
            inner,
            scratch: vec![0.0; MAX_DECODED_SAMPLES],
        })
    }

    /// Decodes a real Opus packet (mono or stereo downmixed to mono by libopus).
    pub fn decode_packet(&mut self, packet_bytes: &[u8]) -> Result<&mut [f32], AudioError> {
        let n = self
            .inner
            .decode_float(packet_bytes, &mut self.scratch, false)?;
        Ok(&mut self.scratch[..n])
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
        let n =
            self.inner
                .decode_float(next_packet, &mut self.scratch[..expected_samples], true)?;
        Ok(&mut self.scratch[..n])
    }

    /// Synthesizes one concealed frame of `expected_samples` via libopus PLC.
    pub fn decode_plc(&mut self, expected_samples: usize) -> Result<&mut [f32], AudioError> {
        if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&expected_samples) {
            return Err(AudioError::InvalidPacket);
        }
        let n = self
            .inner
            .decode_float(&[], &mut self.scratch[..expected_samples], false)?;
        Ok(&mut self.scratch[..n])
    }

    pub fn reset(&mut self) -> Result<(), AudioError> {
        self.inner.reset_state()?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn opus_roundtrip_fec_and_plc_produce_valid_audio() {
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut dec = VoiceDecoder::new().unwrap_or_else(|e| panic!("{e}"));

        let mut pcm = [0.0f32; FRAME_SAMPLES];
        for (i, s) in pcm.iter_mut().enumerate() {
            *s = 0.35
                * (2.0 * std::f32::consts::PI * 330.0 * i as f32 / TARGET_SAMPLE_RATE as f32).sin();
        }

        let mut pkt1 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n1 = enc
            .encode_frame(&pcm, &mut pkt1)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(n1 > 0 && n1 <= MAX_OPUS_FRAME_BYTES);
        assert_eq!(
            packet_sample_count(&pkt1[..n1]).unwrap_or_else(|e| panic!("{e}")),
            FRAME_SAMPLES
        );

        let mut pkt2 = [0u8; MAX_OPUS_FRAME_BYTES];
        let n2 = enc
            .encode_frame(&pcm, &mut pkt2)
            .unwrap_or_else(|e| panic!("{e}"));

        let decoded = dec
            .decode_packet(&pkt1[..n1])
            .unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(decoded.len(), FRAME_SAMPLES);
        assert!(decoded.iter().all(|s| s.is_finite()));

        // Switching to music mode and back must succeed and stay within TeamSpeak's 484-byte budget.
        enc.set_music_mode(true).unwrap_or_else(|e| panic!("{e}"));
        assert!(enc.is_music_mode());
        let mut music_pkt = [0u8; MAX_OPUS_FRAME_BYTES];
        let nm = enc
            .encode_frame(&pcm, &mut music_pkt)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(nm > 0 && nm <= MAX_OPUS_FRAME_BYTES);
        let decoded_music = dec
            .decode_packet(&music_pkt[..nm])
            .unwrap_or_else(|e| panic!("{e}"));
        assert_eq!(decoded_music.len(), FRAME_SAMPLES);
        assert!(decoded_music.iter().all(|s| s.is_finite()));

        enc.set_music_mode(false).unwrap_or_else(|e| panic!("{e}"));
        assert!(!enc.is_music_mode());
        let nv = enc
            .encode_frame(&pcm, &mut music_pkt)
            .unwrap_or_else(|e| panic!("{e}"));
        assert!(nv > 0 && nv <= MAX_OPUS_FRAME_BYTES);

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
