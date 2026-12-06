use std::collections::{HashMap, VecDeque};

use crate::leveler::SpeakerLeveler;

pub const TARGET_SAMPLE_RATE: u32 = 48_000;
pub const FRAME_SAMPLES: usize = 960;
const PRIME_SAMPLES: usize = FRAME_SAMPLES;
const MAX_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
const IDLE_PRUNE_SAMPLES: usize = (TARGET_SAMPLE_RATE as usize) * 2;

struct SpeakerTrack {
    queue: VecDeque<f32>,
    leveler: SpeakerLeveler,
    primed: bool,
    idle_samples: usize,
}

impl SpeakerTrack {
    fn new() -> Self {
        Self {
            queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            leveler: SpeakerLeveler::new(),
            primed: false,
            idle_samples: 0,
        }
    }

    fn push(&mut self, samples: &mut [f32], auto_leveling: bool, target_lufs: f64) {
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
}

/// Mixes independent per-speaker 48kHz mono streams into a single output buffer,
/// applying optional per-speaker EBU R128 loudness normalization before summing.
pub struct SpeakerMixer {
    tracks: HashMap<u64, SpeakerTrack>,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
        }
    }

    pub fn push_frame(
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
            .push(samples, auto_leveling, target_lufs);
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

    #[test]
    fn mix_combines_multiple_speakers() {
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.25; FRAME_SAMPLES];
        let mut s2 = vec![0.35; FRAME_SAMPLES];
        mixer.push_frame(1, &mut s1, false, -18.0);
        mixer.push_frame(2, &mut s2, false, -18.0);

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false);

        assert!((out[0] - 0.60).abs() < 1e-5);
        assert!((out[FRAME_SAMPLES - 1] - 0.60).abs() < 1e-5);
    }

    #[test]
    fn muted_drains_and_outputs_silence() {
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.5; FRAME_SAMPLES];
        mixer.push_frame(1, &mut s1, false, -18.0);

        let mut out = vec![1.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, true);
        assert!(out.iter().all(|&s| s == 0.0));

        // Frame was drained while muted, so unmuting next produces silence.
        mixer.mix_into(&mut out, false);
        assert!(out.iter().all(|&s| s == 0.0));
    }

    #[test]
    fn remove_speaker_drops_buffered_audio() {
        let mut mixer = SpeakerMixer::new();
        let mut s1 = vec![0.4; FRAME_SAMPLES];
        mixer.push_frame(7, &mut s1, false, -18.0);
        mixer.remove_speaker(7);

        let mut out = vec![0.0; FRAME_SAMPLES];
        mixer.mix_into(&mut out, false);
        assert!(out.iter().all(|&s| s == 0.0));
    }
}
