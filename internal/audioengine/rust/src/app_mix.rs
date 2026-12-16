use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};

use opus_codec::{Encoder, soft_clip_stereo};
use ringbuf::HeapCons;
use ringbuf::traits::{Consumer, Observer};

use crate::dsp::FRAME_SAMPLES;
use crate::error::AudioError;

const _: () = {
    assert!(app_audio_capture::SAMPLE_RATE == opus_codec::SAMPLE_RATE);
    assert!(app_audio_capture::FRAME_SAMPLES == opus_codec::FRAME_SAMPLES);
};

pub(crate) const APP_HANGOVER_FRAMES: usize = 5; // 5 * 20ms = 100ms tail to absorb app-capture jitter
const APP_MAX_BACKLOG_FRAMES: usize = 4; // 80ms ceiling for smooth music playback

pub struct AppAudio {
    consumer: HeapCons<[f32; 2]>,
    alive: Arc<AtomicBool>,
    encoder: Encoder,
    clip_memory: [f32; 2],
    samples: [[f32; 2]; FRAME_SAMPLES],
    primed: bool,
    hangover: usize,
}

impl AppAudio {
    pub fn new(consumer: HeapCons<[f32; 2]>, alive: Arc<AtomicBool>) -> Result<Self, AudioError> {
        Ok(Self {
            consumer,
            alive,
            encoder: Encoder::music()?,
            clip_memory: [0.0; 2],
            samples: [[0.0; 2]; FRAME_SAMPLES],
            primed: false,
            hangover: 0,
        })
    }
    pub fn drain(&mut self) {
        self.consumer.skip(self.consumer.occupied_len());
        self.primed = false;
        self.hangover = 0;
    }
    pub fn reset_encoder(&mut self) -> Result<(), opus_codec::Error> {
        self.clip_memory = [0.0; 2];
        self.encoder.reset()
    }
    pub fn ended(&self) -> bool {
        !self.alive.load(Ordering::Acquire) && self.consumer.occupied_len() < FRAME_SAMPLES
    }
    pub fn encode(
        &mut self,
        mic: &[f32; FRAME_SAMPLES],
        app_active: bool,
        app_vol: f32,
        out: &mut [u8],
    ) -> Result<usize, opus_codec::Error> {
        for (pair, &mic) in self.samples.iter_mut().zip(mic) {
            for sample in pair {
                *sample = if app_active {
                    *sample * app_vol + mic
                } else {
                    mic
                };
            }
        }
        soft_clip_stereo(&mut self.samples, &mut self.clip_memory);
        self.encoder.encode_frame(self.samples.as_flattened(), out)
    }
    pub fn read(&mut self, has_mic_frame: bool) -> bool {
        let queued = self.consumer.occupied_len() / FRAME_SAMPLES;
        if queued == 0 {
            if has_mic_frame {
                self.hangover = self.hangover.saturating_sub(1);
            }
            self.primed = self.hangover > 0;
            if has_mic_frame && self.primed {
                self.samples.fill([0.0; 2]);
                return true;
            }
            return false;
        }
        // Keep one frame in reserve when the microphone drives the independent app clock.
        let wait =
            has_mic_frame && !self.primed && queued == 1 && self.alive.load(Ordering::Acquire);
        self.primed = true;
        if wait {
            return false;
        }
        self.consumer
            .skip(queued.saturating_sub(APP_MAX_BACKLOG_FRAMES) * FRAME_SAMPLES);
        self.consumer.pop_slice(&mut self.samples);
        if self.samples.as_flattened().iter().any(|&v| v != 0.0) {
            self.hangover = APP_HANGOVER_FRAMES;
        } else {
            self.hangover = self.hangover.saturating_sub(1);
        }
        self.hangover > 0
    }
}
