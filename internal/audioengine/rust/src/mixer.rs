use std::collections::{HashMap, VecDeque};
use std::time::Duration;

use opus2::{Channels, packet};

use crate::codec::{VoiceDecoder, has_fec};
use crate::dsp::{BusLimiter, FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::jitter::{AdaptiveJitterBuffer, MAX_RECV_OPUS_BYTES, PopAction, PushOutcome};
use crate::leveler::{DEFAULT_TARGET_LUFS, FrameKind, SpeakerLeveler};
use crate::stats::AtomicStats;

const MAX_PCM_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
pub const TRACK_IDLE_TIMEOUT: Duration = Duration::from_secs(2);
const IDLE_PRUNE_SAMPLES: usize =
    TARGET_SAMPLE_RATE as usize * TRACK_IDLE_TIMEOUT.as_secs() as usize;

struct SpeakerTrack {
    pcm_queue: VecDeque<[f32; 2]>,
    jitter: AdaptiveJitterBuffer,
    decoder: Option<VoiceDecoder>,
    packet_scratch: [u8; MAX_RECV_OPUS_BYTES],
    idle_samples: usize,
    gain: f32,
}

impl SpeakerTrack {
    fn new() -> Self {
        Self {
            pcm_queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            jitter: AdaptiveJitterBuffer::new(),
            decoder: None,
            packet_scratch: [0; MAX_RECV_OPUS_BYTES],
            idle_samples: 0,
            gain: 1.0,
        }
    }

    fn refill_from_jitter(
        &mut self,
        needed: usize,
        key: u64,
        levelers: &mut HashMap<u64, SpeakerLeveler>,
        target: Option<f64>,
        stats: &AtomicStats,
    ) {
        while self.pcm_queue.len() < needed {
            let (len, expected, kind) = match self.jitter.pop_deadline(&mut self.packet_scratch) {
                PopAction::Idle => break,
                PopAction::EndOfSpeech => {
                    if let Some(dec) = self.decoder.as_mut() {
                        let _ = dec.reset();
                    }
                    break;
                }
                PopAction::Decode { len } => (len, 0, FrameKind::Normal),
                PopAction::Fec {
                    len,
                    expected_samples,
                } => (len, expected_samples, FrameKind::Fec),
                PopAction::Plc { expected_samples } => (0, expected_samples, FrameKind::Plc),
            };
            let packet = &self.packet_scratch[..len];
            let kind = if kind == FrameKind::Fec && !has_fec(packet) {
                FrameKind::Plc
            } else {
                kind
            };
            if kind != FrameKind::Plc {
                let Ok(channels) = packet::get_nb_channels(packet) else {
                    break;
                };
                if self.decoder.as_ref().is_none_or(|d| d.channels != channels) {
                    self.decoder = VoiceDecoder::new(channels).ok();
                }
            }
            let Some(dec) = self.decoder.as_mut() else {
                break;
            };
            let channels = dec.channels;
            let result = match kind {
                FrameKind::Normal => dec.decode_packet(packet),
                FrameKind::Fec => dec.recover(Some(packet), expected),
                FrameKind::Plc => dec.recover(None, expected),
            };
            let Ok(samples) = result else { break };
            match kind {
                FrameKind::Fec => stats.inc_frame_fec(),
                FrameKind::Plc => stats.inc_frame_plc(),
                FrameKind::Normal => (),
            }
            apply_level(levelers, key, samples, channels, kind, target);
            if channels == Channels::Stereo {
                self.pcm_queue
                    .extend(samples.as_chunks::<2>().0.iter().copied());
            } else {
                self.pcm_queue.extend(samples.iter().map(|&v| [v; 2]));
            }
        }
    }
}

fn apply_level(
    levelers: &mut HashMap<u64, SpeakerLeveler>,
    key: u64,
    samples: &mut [f32],
    channels: Channels,
    kind: FrameKind,
    target: Option<f64>,
) {
    if let Some(lufs) = target.filter(|_| channels == Channels::Mono) {
        levelers
            .entry(key)
            .or_insert_with(SpeakerLeveler::new)
            .process_in_place(samples, kind, lufs);
    } else if levelers
        .get_mut(&key)
        .is_some_and(|previous| previous.release_voice_gain(samples, channels as usize))
    {
        levelers.remove(&key);
    }
}

/// Mixes independent per-speaker 48kHz streams on the dedicated playback DSP thread.
///
/// `levelers` are stored separately from transient `tracks` so a speaker's learned loudness
/// and gain persist across speech pauses rather than resetting every 2 seconds.
pub struct SpeakerMixer {
    tracks: HashMap<u64, Box<SpeakerTrack>>,
    levelers: HashMap<u64, SpeakerLeveler>,
    pub target_lufs: f64,
    bus_limiter: BusLimiter,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
            levelers: HashMap::new(),
            target_lufs: DEFAULT_TARGET_LUFS,
            bus_limiter: BusLimiter::new(),
        }
    }

    pub fn is_idle(&self) -> bool {
        self.tracks
            .values()
            .all(|t| t.pcm_queue.is_empty() && !t.jitter.is_primed())
    }

    pub fn has_pending(&self) -> bool {
        self.tracks
            .values()
            .any(|t| !t.pcm_queue.is_empty() || !t.jitter.is_idle())
    }

    pub fn push_opus(
        &mut self,
        speaker_key: u64,
        seq: u16,
        arrival_us: i64,
        gain: f32,
        packet: &[u8],
        stats: &AtomicStats,
    ) {
        if packet.is_empty() {
            if let Some(track) = self.tracks.get_mut(&speaker_key) {
                track.jitter.push(seq, packet, arrival_us);
            }
            return;
        }

        stats.inc_packet_received();

        let track = self
            .tracks
            .entry(speaker_key)
            .or_insert_with(|| Box::new(SpeakerTrack::new()));
        track.idle_samples = 0;
        track.gain = gain;
        let outcome = track.jitter.push(seq, packet, arrival_us);
        Self::record_outcome(outcome, stats);
    }

    pub fn push_pcm(&mut self, speaker_key: u64, samples: &mut [f32], auto_leveling: bool) {
        if samples.is_empty() {
            return;
        }
        apply_level(
            &mut self.levelers,
            speaker_key,
            samples,
            Channels::Mono,
            FrameKind::Normal,
            auto_leveling.then_some(self.target_lufs),
        );
        let track = self
            .tracks
            .entry(speaker_key)
            .or_insert_with(|| Box::new(SpeakerTrack::new()));
        track.idle_samples = 0;
        let samples = &samples[samples.len().saturating_sub(MAX_PCM_QUEUE_SAMPLES)..];
        let overflow =
            (track.pcm_queue.len() + samples.len()).saturating_sub(MAX_PCM_QUEUE_SAMPLES);
        track.pcm_queue.drain(..overflow);
        track.pcm_queue.extend(samples.iter().map(|&v| [v; 2]));
    }

    pub fn remove_speaker(&mut self, speaker_key: u64) {
        self.tracks.remove(&speaker_key);
        self.levelers.remove(&speaker_key);
    }

    pub fn has_tracks(&self) -> bool {
        !self.tracks.is_empty()
    }

    pub fn clear_tracks(&mut self) {
        self.tracks.clear();
    }

    pub fn clear(&mut self) {
        self.clear_tracks();
        self.levelers = HashMap::new();
        self.bus_limiter = BusLimiter::new();
    }

    /// Mixes all active speakers into `out` and returns whether any speaker produced samples.
    pub fn mix_into(
        &mut self,
        out: &mut [[f32; 2]],
        muted: bool,
        auto_leveling: bool,
        output_volume: f32,
        stats: &AtomicStats,
    ) -> bool {
        out.fill([0.0; 2]);
        let diagnostics = stats.enabled();
        if self.tracks.is_empty() {
            if diagnostics {
                stats.set_playback_metrics(0, None);
            }
            return false;
        }

        let frames = out.len();
        let mut max_jitter_ms = 0u64;
        let mut produced_any = false;
        let mut gain_sum = 0.0;
        let mut voices = 0u32;
        let levelers = &mut self.levelers;

        self.tracks.retain(|&key, track| {
            track.refill_from_jitter(
                frames,
                key,
                levelers,
                auto_leveling.then_some(self.target_lufs),
                stats,
            );
            if diagnostics && !track.jitter.is_idle() {
                max_jitter_ms = max_jitter_ms.max(track.jitter.target_buffer_ms());
            }

            if track.pcm_queue.is_empty() {
                track.idle_samples = track.idle_samples.saturating_add(frames);
                return !track.jitter.is_idle() || track.idle_samples < IDLE_PRUNE_SAMPLES;
            }

            produced_any = true;
            if diagnostics
                && auto_leveling
                && !muted
                && track
                    .decoder
                    .as_ref()
                    .is_none_or(|d| d.channels == Channels::Mono)
            {
                if let Some(leveler) = levelers.get(&key) {
                    gain_sum += leveler.gain_db;
                    voices += 1;
                }
            }
            let available = track.pcm_queue.len().min(frames);
            if muted {
                track.pcm_queue.drain(..available);
            } else {
                for (dst, sample) in out.iter_mut().zip(track.pcm_queue.drain(..available)) {
                    dst[0] += sample[0] * track.gain;
                    dst[1] += sample[1] * track.gain;
                }
            }

            if available < frames {
                track.idle_samples = track.idle_samples.saturating_add(frames - available);
            } else {
                track.idle_samples = 0;
            }
            !track.jitter.is_idle() || track.idle_samples < IDLE_PRUNE_SAMPLES
        });

        if diagnostics {
            stats.set_playback_metrics(
                max_jitter_ms,
                (voices > 0).then(|| gain_sum / f64::from(voices)),
            );
        }

        if !muted && produced_any {
            if (output_volume - 1.0).abs() > 1e-4 {
                for sample in out.as_flattened_mut() {
                    *sample *= output_volume;
                }
            }
            self.bus_limiter.process_stereo(out);
        }
        produced_any
    }

    fn record_outcome(outcome: PushOutcome, stats: &AtomicStats) {
        match outcome {
            PushOutcome::Reordered => stats.inc_packet_reordered(),
            PushOutcome::Duplicate => stats.inc_packet_duplicate(),
            PushOutcome::Late => stats.inc_packet_late(),
            PushOutcome::Invalid => stats.inc_packet_invalid(),
            PushOutcome::Accepted | PushOutcome::EndOfSpeech => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mix_combines_multiple_speakers() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut s1 = [0.25f32; 4];
        let mut s2 = [0.35f32; 4];
        mixer.push_pcm(1, &mut s1, false);
        mixer.push_pcm(2, &mut s2, false);

        let mut out = [[0.0f32; 2]; 4];
        assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));
        for &sample in out.as_flattened() {
            assert!((sample - 0.60).abs() < 1e-5, "got {sample}");
        }
    }

    #[test]
    fn member_gain_follows_auto_leveling() {
        let render = |gain| {
            let mut mixer = SpeakerMixer::new();
            let stats = AtomicStats::new();
            let mut out = [[0.0; 2]; 960];
            for _ in 0..50 {
                mixer.push_pcm(1, &mut [0.025; 960], true);
                for track in mixer.tracks.values_mut() {
                    track.gain = gain;
                }
                mixer.mix_into(&mut out, false, true, 1.0, &stats);
            }
            out[0][0]
        };
        let reference = render(1.0);
        assert!(reference > 0.0);
        assert_eq!(render(0.5), reference * 0.5);
        assert_eq!(render(0.0), 0.0);
    }

    #[test]
    fn muted_drains_and_outputs_silence() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut s = [0.5f32; 8];
        mixer.push_pcm(1, &mut s, false);

        let mut out = [[1.0f32; 2]; 8];
        assert!(mixer.mix_into(&mut out, true, false, 1.0, &stats));
        assert!(out.as_flattened().iter().all(|&v| v == 0.0));

        assert!(!mixer.mix_into(&mut out, false, false, 1.0, &stats));
        assert!(out.as_flattened().iter().all(|&v| v == 0.0));
    }

    #[test]
    fn leveler_state_persists_across_long_idle_pauses() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut out = [[0.0f32; 2]; FRAME_SAMPLES];

        stats.set_enabled(true);
        // Feed quiet speech-like signal for ~2s so leveler learns positive boost.
        for idx in 0..100 {
            let base = idx * FRAME_SAMPLES;
            let mut pcm: Vec<f32> = (0..FRAME_SAMPLES)
                .map(|i| {
                    let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                    let f0 = 160.0 + 15.0 * (2.0 * std::f32::consts::PI * 3.0 * t).sin();
                    0.015
                        * (0.6 * (2.0 * std::f32::consts::PI * f0 * t).sin()
                            + 0.3 * (2.0 * std::f32::consts::PI * 2.0 * f0 * t).sin()
                            + 0.15 * (2.0 * std::f32::consts::PI * 3.0 * f0 * t).sin())
                })
                .collect();
            mixer.push_pcm(42, &mut pcm, true);
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }

        let gain_before = mixer.levelers[&42].gain_db;
        assert_eq!(stats.snapshot().mean_gain_db, Some(gain_before));
        assert!(
            gain_before > 8.0,
            "expected learned boost > 8 dB before pause, got {gain_before:.2}"
        );

        // Simulate > 3s of silence so the transient SpeakerTrack is pruned.
        for _ in 0..160 {
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }
        assert!(
            mixer.tracks.is_empty(),
            "expected idle SpeakerTrack to be pruned"
        );

        let gain_after = mixer.levelers[&42].gain_db;
        assert_eq!(stats.snapshot().mean_gain_db, None);
        assert!(
            (gain_after - gain_before).abs() < 1e-6,
            "expected leveler gain to persist across pause: before={gain_before:.2}, after={gain_after:.2}"
        );
    }

    #[test]
    fn missing_frame_counts_only_actual_inband_fec() {
        // libopus SILK frame carrying LBRR and a CELT silence frame without redundancy.
        let silk = [
            8, 195, 109, 135, 162, 240, 158, 247, 81, 2, 180, 201, 144, 107, 197, 165, 162, 159,
            192, 17, 60, 213, 156, 151, 69, 76, 252, 125, 9, 187, 196, 108, 248, 171, 25, 81, 242,
            89, 252, 132, 131, 248, 202, 140,
        ];
        let celt = [0xfc, 0xff, 0xfe];
        for (packet, fec, plc) in [(&silk[..], 1, 0), (&celt[..], 0, 1)] {
            let mut mixer = SpeakerMixer::new();
            let stats = AtomicStats::new();
            stats.set_enabled(true);
            let mut out = [[0.0f32; 2]; FRAME_SAMPLES];
            mixer.push_opus(7, 1, 0, 1.0, packet, &stats);
            assert!(!mixer.mix_into(&mut out, false, false, 1.0, &stats));
            mixer.push_opus(7, 3, 40_000, 1.0, packet, &stats);
            assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));
            assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));
            let snap = stats.snapshot();
            assert_eq!(snap.packets_received, 2);
            assert_eq!((snap.frames_fec, snap.frames_plc), (fec, plc));
            assert!(out.as_flattened().iter().all(|s| s.is_finite()));
        }
    }

    #[test]
    fn output_gain_200_percent_passes_through_bus_limiter() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut pcm = [0.75f32; 128];
        mixer.push_pcm(1, &mut pcm, false);

        let mut out = [[0.0f32; 2]; 128];
        assert!(mixer.mix_into(&mut out, false, false, 2.0, &stats));
        let max_abs = out
            .as_flattened()
            .iter()
            .fold(0.0f32, |acc, &v| acc.max(v.abs()));
        // 0.75 * 2.0 = 1.50 must be softly limited by BusLimiter (< 1.0) instead of hard-clipping at 1.0.
        assert!(
            max_abs > 0.75 && max_abs < 0.99,
            "expected BusLimiter ceiling < 0.99, got {max_abs}"
        );
    }
}
