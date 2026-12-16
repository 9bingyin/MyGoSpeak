use std::collections::{HashMap, VecDeque, hash_map::Entry};
use std::time::{Duration, SystemTime};

use opus_codec::{Channels, Decoder, packet_channels};

use crate::dsp::PLAYBACK_TARGET_RING_SAMPLES;
use crate::dsp::{BusLimiter, FRAME_SAMPLES, TARGET_SAMPLE_RATE};
use crate::jitter::{AdaptiveJitterBuffer, MAX_RECV_OPUS_BYTES, PopAction, PushOutcome};
use crate::leveler::{
    DEFAULT_TARGET_LUFS, FrameKind, MAX_SPEECH_LUFS, MIN_SPEECH_LUFS, SpeakerLeveler,
};
use crate::state::{MixerEvent, SharedState, SpeakerGain, SpeakerLevel};
use ringbuf::{
    HeapProd,
    traits::{Observer, Producer},
};
use std::sync::{
    atomic::Ordering,
    mpsc::{Receiver, RecvTimeoutError},
};

const PLAYBACK_CHUNK_SAMPLES: usize = 480; // 10ms chunk at 48kHz

use crate::stats::AtomicStats;

const MAX_PCM_QUEUE_SAMPLES: usize = FRAME_SAMPLES * 12;
pub const TRACK_IDLE_TIMEOUT: Duration = Duration::from_secs(2);
const IDLE_PRUNE_SAMPLES: usize =
    TARGET_SAMPLE_RATE as usize * TRACK_IDLE_TIMEOUT.as_secs() as usize;

struct SpeakerTrack {
    pcm_queue: VecDeque<[f32; 2]>,
    jitter: AdaptiveJitterBuffer,
    decoder: Option<Decoder>,
    packet_scratch: [u8; MAX_RECV_OPUS_BYTES],
    idle_samples: usize,
    gain: SpeakerGain,
}

impl SpeakerTrack {
    fn new() -> Self {
        Self {
            pcm_queue: VecDeque::with_capacity(FRAME_SAMPLES * 4),
            jitter: AdaptiveJitterBuffer::new(),
            decoder: None,
            packet_scratch: [0; MAX_RECV_OPUS_BYTES],
            idle_samples: 0,
            gain: SpeakerGain::UNITY,
        }
    }

    fn refill_from_jitter(
        &mut self,
        needed: usize,
        key: u64,
        levelers: &mut SpeakerLevels,
        target: Option<f64>,
        stats: &AtomicStats,
    ) -> Result<(), opus_codec::Error> {
        while self.pcm_queue.len() < needed {
            let (len, expected, kind) = match self.jitter.pop_deadline(&mut self.packet_scratch) {
                PopAction::Idle => break,
                PopAction::EndOfSpeech => {
                    if let Some((_, leveler)) = levelers.active.get_mut(&key) {
                        leveler.end_talkspurt();
                    }
                    if let Some(dec) = self.decoder.as_mut() {
                        dec.reset()?;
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
            if kind == FrameKind::Normal {
                let Some(channels) = packet_channels(packet) else {
                    stats.inc_packet_invalid();
                    continue;
                };
                if self
                    .decoder
                    .as_ref()
                    .is_none_or(|d| d.channels() != channels)
                {
                    self.decoder = Some(Decoder::new(channels)?);
                }
            }
            let Some(dec) = self.decoder.as_mut() else {
                break;
            };
            let channels = dec.channels();
            let result = match kind {
                FrameKind::Normal => dec
                    .decode_packet(packet)
                    .map(|pcm| (pcm, FrameKind::Normal)),
                FrameKind::Fec | FrameKind::Plc => {
                    let next = (kind == FrameKind::Fec).then_some(packet);
                    dec.recover(next, expected)
                        .map(|(pcm, fec)| (pcm, if fec { FrameKind::Fec } else { FrameKind::Plc }))
                }
            };
            let (samples, kind) = match result {
                Err(err) if err.is_invalid_packet() => {
                    stats.inc_packet_invalid();
                    continue;
                }
                other => other?,
            };
            match kind {
                FrameKind::Fec => stats.inc_frame_fec(),
                FrameKind::Plc => stats.inc_frame_plc(),
                FrameKind::Normal => (),
            }
            levelers.apply(key, self.gain.level_key, samples, channels, kind, target);
            if channels == Channels::Stereo {
                self.pcm_queue
                    .extend(samples.as_chunks::<2>().0.iter().copied());
            } else {
                self.pcm_queue.extend(samples.iter().map(|&v| [v; 2]));
            }
        }
        Ok(())
    }
}

const GAIN_TTL: Duration = Duration::from_hours(7 * 24);
const LEVEL_REFRESH_INTERVAL: Duration = Duration::from_secs(300);
const LEVEL_CHANGE_THRESHOLD_DB: f64 = 0.25;
const MAX_REMEMBERED_GAINS: usize = 256;

impl SpeakerLevel {
    fn valid_at(&self, now: SystemTime) -> bool {
        self.level_key != 0
            && (MIN_SPEECH_LUFS..=MAX_SPEECH_LUFS).contains(&self.speech_lufs)
            && now
                .duration_since(self.learned_at)
                .is_ok_and(|age| age < GAIN_TTL)
    }
}

#[derive(Default)]
struct SpeakerLevels {
    active: HashMap<u64, (u64, SpeakerLeveler)>,
    remembered: HashMap<u64, SpeakerLevel>,
}

impl SpeakerLevels {
    fn apply(
        &mut self,
        key: u64,
        level_key: u64,
        samples: &mut [f32],
        channels: Channels,
        kind: FrameKind,
        target: Option<f64>,
    ) {
        let entry = self.active.entry(key);
        let Some(lufs) = target.filter(|_| channels == Channels::Mono) else {
            if let Entry::Occupied(mut active) = entry {
                let (id, leveler) = active.get_mut();
                if *id != level_key || leveler.release_voice_gain(samples, channels as usize) {
                    active.remove();
                }
            }
            return;
        };
        let (_, leveler) = match entry {
            Entry::Occupied(active) if active.get().0 == level_key => active.into_mut(),
            slot => {
                let previous = self
                    .remembered
                    .get(&level_key)
                    .filter(|level| level.valid_at(SystemTime::now()))
                    .map(|level| level.speech_lufs);
                slot.insert_entry((level_key, SpeakerLeveler::new(previous, lufs)))
                    .into_mut()
            }
        };
        let learned_lufs = leveler.process_in_place(samples, kind, lufs);
        if level_key == 0 {
            return;
        }
        let Some(speech_lufs) = learned_lufs else {
            return;
        };
        let now = SystemTime::now();
        let should_update = self.remembered.get(&level_key).is_none_or(|prev| {
            (prev.speech_lufs - speech_lufs).abs() >= LEVEL_CHANGE_THRESHOLD_DB
                || now
                    .duration_since(prev.learned_at)
                    .is_ok_and(|age| age >= LEVEL_REFRESH_INTERVAL)
        });
        if !should_update {
            return;
        }
        self.remembered.insert(
            level_key,
            SpeakerLevel {
                level_key,
                speech_lufs,
                learned_at: now,
            },
        );
        if self.remembered.len() > MAX_REMEMBERED_GAINS {
            if let Some((&oldest, _)) = self
                .remembered
                .iter()
                .min_by_key(|(_, level)| level.learned_at)
            {
                self.remembered.remove(&oldest);
            }
        }
    }
}

/// Mixes independent per-speaker 48kHz streams on the dedicated playback DSP thread.
///
/// `levelers` are stored separately from transient `tracks` so a speaker's learned loudness
/// and gain persist across speech pauses rather than resetting every 2 seconds.
pub struct SpeakerMixer {
    tracks: HashMap<u64, Box<SpeakerTrack>>,
    levelers: SpeakerLevels,
    pub target_lufs: f64,
    bus_limiter: BusLimiter,
}

impl SpeakerMixer {
    pub fn new() -> Self {
        Self {
            tracks: HashMap::new(),
            levelers: SpeakerLevels::default(),
            target_lufs: DEFAULT_TARGET_LUFS,
            bus_limiter: BusLimiter::new(),
        }
    }

    pub fn restore_speaker_levels(&mut self, levels: Vec<SpeakerLevel>) {
        let now = SystemTime::now();
        self.levelers.remembered = levels
            .into_iter()
            .filter(|level| level.valid_at(now))
            .take(MAX_REMEMBERED_GAINS)
            .map(|level| (level.level_key, level))
            .collect();
    }

    pub fn speaker_levels(&mut self) -> Vec<SpeakerLevel> {
        let now = SystemTime::now();
        self.levelers
            .remembered
            .retain(|_, level| level.valid_at(now));
        self.levelers.remembered.values().cloned().collect()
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
        gain: SpeakerGain,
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
        if track.gain.level_key != 0 && track.gain.level_key != gain.level_key {
            **track = SpeakerTrack::new();
        }
        track.idle_samples = 0;
        track.gain = gain;
        let outcome = track.jitter.push(seq, packet, arrival_us);
        Self::record_outcome(outcome, stats);
    }

    pub fn push_pcm(&mut self, speaker_key: u64, samples: &mut [f32], auto_leveling: bool) {
        if samples.is_empty() {
            return;
        }
        self.levelers.apply(
            speaker_key,
            0,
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
        self.levelers.active.remove(&speaker_key);
    }

    pub fn has_tracks(&self) -> bool {
        !self.tracks.is_empty()
    }

    pub fn clear_tracks(&mut self) {
        self.tracks.clear();
        for (_, leveler) in self.levelers.active.values_mut() {
            leveler.end_talkspurt();
        }
    }

    pub fn clear(&mut self) {
        self.tracks.clear();
        self.levelers.active.clear();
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
            if let Err(err) = track.refill_from_jitter(
                frames,
                key,
                levelers,
                auto_leveling.then_some(self.target_lufs),
                stats,
            ) {
                track.decoder = None;
                stats.set_decoder_error(Some(err));
            }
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
                    .is_none_or(|d| d.channels() == Channels::Mono)
            {
                if let Some((_, leveler)) = levelers.active.get(&key) {
                    gain_sum += leveler.playback_gain_db();
                    voices += 1;
                }
            }
            let available = track.pcm_queue.len().min(frames);
            if muted {
                track.pcm_queue.drain(..available);
            } else {
                let volume = track.gain.volume as f32;
                for (dst, sample) in out.iter_mut().zip(track.pcm_queue.drain(..available)) {
                    dst[0] += sample[0] * volume;
                    dst[1] += sample[1] * volume;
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

/// Runs the dedicated non-RT playback DSP worker thread that owns `SpeakerMixer` exclusively
/// and feeds the CPAL playback callback through a lock-free SPSC ring buffer.
pub fn run_mixer_worker(rx: &Receiver<MixerEvent>, shared: &SharedState) {
    let mut mixer = SpeakerMixer::new();
    let mut sink: Option<HeapProd<[f32; 2]>> = None;
    let mut mix_buf = [[0.0; 2]; PLAYBACK_CHUNK_SAMPLES];

    let apply_event =
        |ev: MixerEvent, mixer: &mut SpeakerMixer, sink: &mut Option<HeapProd<[f32; 2]>>| -> bool {
            match ev {
                MixerEvent::Opus {
                    speaker_key,
                    seq,
                    arrival_us,
                    gain,
                    packet,
                    len,
                } => {
                    if sink.is_some() {
                        mixer.push_opus(
                            speaker_key,
                            seq,
                            arrival_us,
                            gain,
                            &packet[..len],
                            &shared.stats,
                        );
                    }
                }
                MixerEvent::Pcm {
                    speaker_key,
                    mut samples,
                    len,
                } => {
                    if sink.is_some() {
                        let auto_leveling =
                            speaker_key != 0 && shared.auto_leveling.load(Ordering::Relaxed);
                        mixer.push_pcm(speaker_key, &mut samples[..len], auto_leveling);
                    }
                }
                MixerEvent::TargetLufs(target) => mixer.target_lufs = target,
                MixerEvent::RestoreSpeakerLevels(levels) => mixer.restore_speaker_levels(levels),
                MixerEvent::SpeakerLevels(reply) => {
                    let _ = reply.send(mixer.speaker_levels());
                }
                MixerEvent::RemoveSpeaker(key) => mixer.remove_speaker(key),
                MixerEvent::ResetAll => {
                    mixer.clear();
                    shared.stats.set_decoder_error(None);
                }
                MixerEvent::AttachSink(prod) => {
                    *sink = Some(prod);
                    shared.playback_active.store(false, Ordering::Relaxed);
                }
                MixerEvent::DetachSink => {
                    *sink = None;
                    mixer.clear();
                    shared.stats.set_decoder_error(None);
                    shared.playback_active.store(false, Ordering::Relaxed);
                }
                MixerEvent::Shutdown => return false,
            }
            true
        };

    loop {
        while let Ok(ev) = rx.try_recv() {
            if !apply_event(ev, &mut mixer, &mut sink) {
                return;
            }
        }

        if let Some(prod) = sink.as_mut() {
            while !mixer.is_idle()
                && prod.occupied_len() < PLAYBACK_TARGET_RING_SAMPLES
                && prod.vacant_len() >= PLAYBACK_CHUNK_SAMPLES
            {
                let muted = shared.output_muted.load(Ordering::Relaxed);
                let auto_leveling = shared.auto_leveling.load(Ordering::Relaxed);
                let out_vol = shared.output_volume();
                let produced =
                    mixer.mix_into(&mut mix_buf, muted, auto_leveling, out_vol, &shared.stats);
                if produced {
                    let _ = prod.push_slice(&mix_buf);
                } else {
                    break;
                }
            }
            shared
                .playback_active
                .store(!mixer.is_idle(), Ordering::Relaxed);
        }

        let idle = !mixer.has_pending();
        if idle && shared.stats.enabled() {
            shared.stats.set_playback_metrics(0, None);
        }
        // Once every speaker is silent, mix_into no longer advances the idle timers.
        let event = if !idle {
            rx.recv_timeout(Duration::from_millis(2))
        } else if mixer.has_tracks() {
            rx.recv_timeout(TRACK_IDLE_TIMEOUT)
        } else {
            rx.recv().map_err(|_| RecvTimeoutError::Disconnected)
        };
        match event {
            Ok(ev) => {
                if !apply_event(ev, &mut mixer, &mut sink) {
                    return;
                }
            }
            Err(RecvTimeoutError::Timeout) if idle => mixer.clear_tracks(),
            Err(RecvTimeoutError::Timeout) => (),
            Err(RecvTimeoutError::Disconnected) => return,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use opus_codec::Encoder;
    use std::f32::consts::TAU;

    #[test]
    fn mixer_preserves_attach_and_packet_order() -> Result<(), crate::error::AudioError> {
        use ringbuf::traits::Split;
        let shared = SharedState::new();
        shared.stats.set_enabled(true);
        let (tx, rx) = std::sync::mpsc::sync_channel(4);
        let (sink, _reader) = ringbuf::HeapRb::new(4096).split();
        let packet = MixerEvent::opus(1, 1, 0, SpeakerGain::UNITY, &[0xf8, 0xff, 0xfe])?;
        for event in [MixerEvent::AttachSink(sink), packet, MixerEvent::Shutdown] {
            assert!(tx.send(event).is_ok());
        }
        run_mixer_worker(&rx, &shared);
        assert_eq!(shared.stats.snapshot().packets_received, 1);
        assert!(matches!(
            MixerEvent::opus(1, 2, 0, SpeakerGain::UNITY, &[0; MAX_RECV_OPUS_BYTES + 1]),
            Err(crate::error::AudioError::InvalidPacket)
        ));
        Ok(())
    }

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
                    track.gain.volume = gain;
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

    fn quiet_speech(idx: usize) -> Vec<f32> {
        let base = idx * FRAME_SAMPLES;
        (0..FRAME_SAMPLES)
            .map(|i| {
                let t = (base + i) as f32 / TARGET_SAMPLE_RATE as f32;
                let f0 = 160.0 + 15.0 * (TAU * 3.0 * t).sin();
                0.015
                    * (0.6 * (TAU * f0 * t).sin()
                        + 0.3 * (TAU * 2.0 * f0 * t).sin()
                        + 0.15 * (TAU * 3.0 * f0 * t).sin())
            })
            .collect()
    }

    #[test]
    fn loud_onset_is_controlled_before_mixing_after_quiet_speech() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut out = [[0.0; 2]; FRAME_SAMPLES];
        for idx in 0..200 {
            mixer.push_pcm(1, &mut quiet_speech(idx), true);
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }
        assert!(mixer.levelers.active[&1].1.gain_db > 18.0);
        mixer.clear_tracks();

        for idx in 0..10 {
            let mut loud = quiet_speech(idx);
            for sample in &mut loud {
                *sample *= 48.0;
            }
            mixer.push_pcm(1, &mut loud, true);
            mixer.push_pcm(2, &mut [0.05; FRAME_SAMPLES], false);
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
            let rms = crate::dsp::rms_dbfs(&loud);
            assert!(rms <= -11.9, "frame {idx}: {rms:.1} dBFS");
            for (frame, sample) in out.iter().zip(loud) {
                assert!((frame[0] - sample - 0.05).abs() < 1e-6);
            }
        }
        mixer.clear_tracks();
        assert!(mixer.levelers.active[&1].1.playback_gain_db() > 16.0);
    }

    #[test]
    fn learned_gain_follows_member_across_track_changes_and_expires()
    -> Result<(), crate::error::AudioError> {
        let mut encoder = Encoder::voice()?;
        let mut packet = [0; MAX_RECV_OPUS_BYTES];
        let mut packets = Vec::new();
        for idx in 0..100 {
            let len = encoder.encode_frame(&quiet_speech(idx), &mut packet)?;
            packets.push(packet[..len].to_vec());
        }
        let mut mixer = SpeakerMixer::new();
        let feed = |mixer: &mut SpeakerMixer, track, level_key, frames| {
            let stats = AtomicStats::new();
            stats.set_enabled(true);
            let gain = SpeakerGain {
                level_key,
                ..SpeakerGain::UNITY
            };
            let mut out = [[0.0; 2]; FRAME_SAMPLES];
            for (idx, packet) in packets[..frames].iter().enumerate() {
                mixer.push_opus(track, idx as u16, idx as i64 * 20_000, gain, packet, &stats);
                mixer.mix_into(&mut out, false, true, 1.0, &stats);
            }
            assert!(out.as_flattened().iter().any(|&s| s != 0.0));
            let Some(gain) = stats.snapshot().mean_gain_db else {
                panic!("missing playback gain for member {level_key}");
            };
            gain
        };
        let learned = feed(&mut mixer, 1, 42, 100);
        mixer.remove_speaker(1);
        let resumed = feed(&mut mixer, 2, 42, 8);
        assert!(
            (resumed - learned).abs() < 2.0,
            "expected fast speech-confirmed restore: {learned:.2} -> {resumed:.2}"
        );
        // An unremembered speaker has barely started ramping after 8 frames (~160 ms).
        assert!(feed(&mut mixer, 2, 43, 8) < 5.0);
        mixer.clear();
        assert!(feed(&mut mixer, 3, 42, 8) > learned - 2.0);
        let mut saved = mixer.speaker_levels();
        assert_eq!(saved.len(), 1);
        saved[0].learned_at -= Duration::from_hours(6 * 24);
        let mut restarted = SpeakerMixer::new();
        restarted.restore_speaker_levels(saved.clone());
        // Adapting target LUFS automatically recomputes the restored gain from stored speech_lufs.
        restarted.target_lufs = DEFAULT_TARGET_LUFS + 4.0;
        let resumed_louder = feed(&mut restarted, 4, 42, 8);
        assert!(
            resumed_louder > resumed + 3.0,
            "expected higher target to apply higher gain: {resumed:.2} -> {resumed_louder:.2}"
        );
        // Short utterance (< 1.5s) does not overwrite the remembered record.
        assert_eq!(restarted.speaker_levels(), saved);
        // Legacy records without speech_lufs (deserialized as 0.0) are ignored automatically.
        restarted.restore_speaker_levels(vec![SpeakerLevel {
            level_key: 99,
            speech_lufs: 0.0,
            learned_at: SystemTime::now(),
        }]);
        assert_eq!(restarted.speaker_levels(), Vec::new());
        saved[0].learned_at -= Duration::from_hours(24);
        restarted.clear();
        restarted.restore_speaker_levels(saved);
        assert_eq!(restarted.speaker_levels(), Vec::new());
        assert!(feed(&mut restarted, 5, 42, 8) < 5.0);
        Ok(())
    }

    #[test]
    fn silence_frame_does_not_refresh_or_overwrite_shared_member_history() {
        let mut levels = SpeakerLevels::default();
        let target = Some(DEFAULT_TARGET_LUFS);
        // Normal speech track (key 2) learns quiet speech.
        for idx in 0..90 {
            let mut pcm = quiet_speech(idx);
            levels.apply(2, 42, &mut pcm, Channels::Mono, FrameKind::Normal, target);
        }
        // Whisper track (key 3) sharing the same level_key learns louder speech.
        for idx in 0..90 {
            let mut pcm: Vec<f32> = quiet_speech(idx).into_iter().map(|s| s * 8.0).collect();
            levels.apply(3, 42, &mut pcm, Channels::Mono, FrameKind::Normal, target);
        }
        let Some(before) = levels.remembered.get_mut(&42) else {
            panic!("missing remembered level")
        };
        let louder_lufs = before.speech_lufs;
        before.learned_at -= Duration::from_secs(600);
        let aged_at = before.learned_at;

        // A single silence frame on the old normal track must neither refresh learned_at
        // nor overwrite the newer whisper estimate.
        let mut silence = [0.0f32; FRAME_SAMPLES];
        levels.apply(
            2,
            42,
            &mut silence,
            Channels::Mono,
            FrameKind::Normal,
            target,
        );
        let after = &levels.remembered[&42];
        assert!((after.speech_lufs - louder_lufs).abs() < 1e-9);
        assert_eq!(after.learned_at, aged_at);
    }

    #[test]
    fn leveler_state_persists_across_long_idle_pauses() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        let mut out = [[0.0f32; 2]; FRAME_SAMPLES];

        stats.set_enabled(true);
        for idx in 0..100 {
            let mut pcm = quiet_speech(idx);
            mixer.push_pcm(42, &mut pcm, true);
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }

        let gain_before = mixer.levelers.active[&42].1.gain_db;
        assert_eq!(stats.snapshot().mean_gain_db, Some(gain_before));
        assert!(
            gain_before > 8.0,
            "expected learned boost > 8 dB before pause, got {gain_before:.2}"
        );

        for _ in 0..160 {
            mixer.mix_into(&mut out, false, true, 1.0, &stats);
        }
        assert!(
            mixer.tracks.is_empty(),
            "expected idle SpeakerTrack to be pruned"
        );

        let gain_after = mixer.levelers.active[&42].1.gain_db;
        assert_eq!(stats.snapshot().mean_gain_db, None);
        assert!(
            (gain_after - gain_before).abs() < 1e-6,
            "expected leveler gain to persist across pause: before={gain_before:.2}, after={gain_after:.2}"
        );
    }

    #[test]
    fn corrupt_payload_does_not_discard_the_next_frame() {
        let mut mixer = SpeakerMixer::new();
        let stats = AtomicStats::new();
        stats.set_enabled(true);
        // The duration is readable, but the two-frame packet omits the second size byte.
        mixer.push_opus(7, 1, 0, SpeakerGain::UNITY, &[0xfe, 0xff], &stats);
        mixer.push_opus(
            7,
            2,
            40_000,
            SpeakerGain::UNITY,
            &[0xfc, 0xff, 0xfe],
            &stats,
        );
        let mut out = [[0.0; 2]; FRAME_SAMPLES];
        assert!(mixer.mix_into(&mut out, false, false, 1.0, &stats));
        assert_eq!(stats.snapshot().packets_invalid, 1);
    }

    #[test]
    fn missing_frame_counts_only_actual_inband_fec() {
        // libopus SILK frame carrying LBRR and a CELT silence frame without redundancy.
        let silk = [
            8, 195, 109, 135, 162, 240, 158, 247, 81, 2, 180, 201, 144, 107, 197, 165, 162, 159,
            192, 17, 60, 213, 156, 151, 69, 76, 252, 125, 9, 187, 196, 108, 248, 171, 25, 81, 242,
            89, 252, 132, 131, 248, 202, 140,
        ];
        let celt = [0xf8, 0xff, 0xfe];
        for (first, next, fec, plc) in [
            (&silk[..], &silk[..], 1, 0),
            (&celt[..], &celt[..], 0, 1),
            (&celt[..], &silk[..], 0, 1),
        ] {
            let mut mixer = SpeakerMixer::new();
            let stats = AtomicStats::new();
            stats.set_enabled(true);
            let mut out = [[0.0f32; 2]; FRAME_SAMPLES];
            mixer.push_opus(7, 1, 0, SpeakerGain::UNITY, first, &stats);
            assert!(!mixer.mix_into(&mut out, false, false, 1.0, &stats));
            mixer.push_opus(7, 3, 40_000, SpeakerGain::UNITY, next, &stats);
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
