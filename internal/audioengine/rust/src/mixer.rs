use std::collections::{HashMap, VecDeque};

use crate::codec::VoiceDecoder;
use crate::error::AudioError;
use crate::leveler::SpeakerLeveler;

pub const TARGET_SAMPLE_RATE: u32 = 48_000;
pub const FRAME_SAMPLES: usize = 960;
const PRIME_SAMPLES: usize = FRAME_SAMPLES;
const MAX_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
const IDLE_PRUNE_SAMPLES: usize = (TARGET_SAMPLE_RATE as usize) * 2;

struct SpeakerTrack {
    queue: VecDeque<f32>,
    decoder: Option<VoiceDecoder>,
    leveler: SpeakerLeveler,
    primed: bool,
    idle_samples: usize,
}

impl SpeakerTrack {
    fn new() -> Self {
        Self {
            queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            decoder: None,
            leveler: SpeakerLeveler::new(),
            primed: false,
            idle_samples: 0,
        }
    }

    fn push_pcm(&mut self, samples: &mut [f32], auto_leveling: bool, target_lufs: f64) {
        self.idle_samples = 0;
        if auto_leveling {
            self.leveler.process_in_place(samples, target_lufs);
        }

        let overflow = self
            .queue
            .len()
            .saturating_add(samples.len())
            .saturating_sub(MAX_QUEUE_SAMPLES);
        if overflow > 0 {
            let to_drop = overflow.min(self.queue.len());
            self.queue.drain(..to_drop);
        }
        self.queue.extend(samples.iter().copied());
        if self.queue.len() >= PRIME_SAMPLES {
            self.primed = true;
        }
    }

    fn push_opus(
        &mut self,
        seq: u16,
        packet: &[u8],
        auto_leveling: bool,
        target_lufs: f64,
    ) -> Result<(), AudioError> {
        if packet.is_empty() {
            if let Some(dec) = self.decoder.as_mut() {
                dec.reset_sequence();
            }
            return Ok(());
        }

        if self.decoder.is_none() {
            self.decoder = Some(VoiceDecoder::new()?);
        }

        // Conceal small sequence gaps via libopus PLC before decoding the arrived packet.
        let lost = self
            .decoder
            .as_ref()
            .map_or(0, |dec| dec.lost_frame_count(seq));
        let mut concealed = [0.0f32; FRAME_SAMPLES];
        for _ in 0..lost {
            let n = {
                let Some(dec) = self.decoder.as_mut() else {
                    break;
                };
                let plc = dec.decode_plc()?;
                let n = plc.len().min(concealed.len());
                concealed[..n].copy_from_slice(&plc[..n]);
                n
            };
            self.push_pcm(&mut concealed[..n], auto_leveling, target_lufs);
        }

        let mut leveled = [0.0f32; 5_760];
        let n = {
            let Some(dec) = self.decoder.as_mut() else {
                return Ok(());
            };
            let decoded = dec.decode_packet(seq, packet)?;
            let n = decoded.len().min(leveled.len());
            leveled[..n].copy_from_slice(&decoded[..n]);
            n
        };
        self.push_pcm(&mut leveled[..n], auto_leveling, target_lufs);
        Ok(())
    }
}

/// Mixes independent per-speaker 48kHz mono streams into a single output buffer,
/// decoding Opus packets with PLC and applying per-speaker EBU R128 loudness normalization.
pub struct SpeakerMixer {
    tracks: HashMap<u64, SpeakerTrack>,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
        }
    }

    pub fn push_opus(
        &mut self,
        speaker_id: u64,
        seq: u16,
        packet: &[u8],
        auto_leveling: bool,
        target_lufs: f64,
    ) -> Result<(), AudioError> {
        if packet.is_empty() {
            if let Some(track) = self.tracks.get_mut(&speaker_id) {
                track.push_opus(seq, packet, auto_leveling, target_lufs)?;
            }
            return Ok(());
        }
        self.tracks
            .entry(speaker_id)
            .or_insert_with(SpeakerTrack::new)
            .push_opus(seq, packet, auto_leveling, target_lufs)
    }

    pub fn push_pcm(
        &mut self,
        speaker_id: u64,
        samples: &mut [f32],
        auto_leveling: bool,
        target_lufs: f64,
    ) {
        if samples.is_empty() {
            return;
        }
        self.tracks
            .entry(speaker_id)
            .or_insert_with(SpeakerTrack::new)
            .push_pcm(samples, auto_leveling, target_lufs);
    }

    pub fn remove_speaker(&mut self, speaker_id: u64) {
        self.tracks.remove(&speaker_id);
    }

    pub fn clear(&mut self) {
        self.tracks.clear();
    }

    pub fn mix_into(&mut self, out: &mut [f32], muted: bool) {
        out.fill(0.0);
        if self.tracks.is_empty() {
            return;
        }

        let frames = out.len();
        self.tracks.retain(|_, track| {
            if !track.primed {
                track.idle_samples = track.idle_samples.saturating_add(frames);
                return track.idle_samples < IDLE_PRUNE_SAMPLES;
            }

            if track.queue.is_empty() {
                track.primed = false;
                track.idle_samples = track.idle_samples.saturating_add(frames);
                return track.idle_samples < IDLE_PRUNE_SAMPLES;
            }

            let available = track.queue.len().min(frames);
            if muted {
                track.queue.drain(..available);
            } else {
                for (dst, sample) in out.iter_mut().zip(track.queue.drain(..available)) {
                    *dst += sample;
                }
            }

            if available < frames {
                track.primed = false;
                track.idle_samples = track.idle_samples.saturating_add(frames - available);
            } else {
                track.idle_samples = 0;
            }
            track.idle_samples < IDLE_PRUNE_SAMPLES
        });

        if !muted {
            for sample in out.iter_mut() {
                if sample.abs() > 0.9 {
                    *sample = sample.tanh();
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::codec::{MAX_OPUS_FRAME_BYTES, VoiceEncoder};

    #[test]
    fn mix_combines_multiple_speakers() {
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.25; FRAME_SAMPLES];
        let mut s2 = vec![0.35; FRAME_SAMPLES];
        mixer.push_pcm(1, &mut s1, false, -18.0);
        mixer.push_pcm(2, &mut s2, false, -18.0);

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false);

        assert!((out[0] - 0.60).abs() < 1e-5);
        assert!((out[FRAME_SAMPLES - 1] - 0.60).abs() < 1e-5);
    }

    #[test]
    fn muted_drains_and_outputs_silence() {
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.5; FRAME_SAMPLES];
        mixer.push_pcm(1, &mut s1, false, -18.0);

        let mut out = vec![1.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, true);
        assert!(out.iter().all(|&s| s == 0.0));

        mixer.mix_into(&mut out, false);
        assert!(out.iter().all(|&s| s == 0.0));
    }

    #[test]
    fn remove_speaker_drops_buffered_audio() {
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.4; FRAME_SAMPLES];
        mixer.push_pcm(7, &mut s1, false, -18.0);
        mixer.remove_speaker(7);

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false);
        assert!(out.iter().all(|&s| s == 0.0));
    }

    #[test]
    fn push_opus_decodes_and_mixes() {
        let mut enc = VoiceEncoder::new().unwrap_or_else(|e| panic!("{e}"));
        let mut mixer = SpeakerMixer::new();

        let pcm: Vec<f32> = (0..FRAME_SAMPLES)
            .map(|i| {
                0.35 * (2.0 * std::f32::consts::PI * 300.0 * i as f32 / TARGET_SAMPLE_RATE as f32)
                    .sin()
            })
            .collect();
        let mut pkt = [0u8; MAX_OPUS_FRAME_BYTES];
        let n = enc
            .encode_frame(&pcm, &mut pkt)
            .unwrap_or_else(|e| panic!("{e}"));

        mixer
            .push_opus(42, 1, &pkt[..n], true, -18.0)
            .unwrap_or_else(|e| panic!("{e}"));

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false);
        let energy: f32 = out.iter().map(|s| s * s).sum();
        assert!(energy > 0.01, "expected audible mixed opus output");
    }
}
