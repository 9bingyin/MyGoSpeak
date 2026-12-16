//! 48 kHz Opus for voice and live audio. Frame sizes are per channel.
use std::{ffi::CStr, fmt, ptr::NonNull};

use opusic_sys::{self as ffi, opus_encoder_ctl as ctl};

pub const SAMPLE_RATE: u32 = 48_000;
pub const FRAME_SAMPLES: usize = SAMPLE_RATE as usize / 50;
const MAX_DECODED_SAMPLES: usize = 5_760; // 120 ms
const MIN_DECODED_SAMPLES: usize = 120; // 2.5 ms

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(&'static str),
    Libopus(i32),
}

impl Error {
    pub fn is_invalid_packet(&self) -> bool {
        matches!(self, Self::Libopus(ffi::OPUS_INVALID_PACKET))
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let code = match self {
            Self::Invalid(reason) => return write!(f, "Opus: {reason}"),
            Self::Libopus(code) => *code,
        };
        // SAFETY: libopus returns a static NUL-terminated string for every error code.
        let message = unsafe { CStr::from_ptr(ffi::opus_strerror(code)) };
        write!(f, "Opus: {}", message.to_string_lossy())
    }
}

impl std::error::Error for Error {}

fn check(code: i32) -> Result<usize, Error> {
    usize::try_from(code).map_err(|_| Error::Libopus(code))
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Channels {
    Mono = 1,
    Stereo = 2,
}

pub fn packet_channels(packet: &[u8]) -> Option<Channels> {
    let toc = packet.first()?;
    // SAFETY: this query reads only the TOC byte.
    match unsafe { ffi::opus_packet_get_nb_channels(toc) } {
        1 => Some(Channels::Mono),
        2 => Some(Channels::Stereo),
        _ => None,
    }
}

fn packet_len(packet: &[u8]) -> Result<i32, Error> {
    if packet.is_empty() {
        return Err(Error::Invalid("empty packet"));
    }
    i32::try_from(packet.len()).map_err(|_| Error::Invalid("packet too large"))
}

fn has_fec(packet: &[u8]) -> bool {
    let Ok(len) = packet_len(packet) else {
        return false;
    };
    // SAFETY: libopus reads the TOC before checking length; the packet is nonempty.
    unsafe { ffi::opus_packet_has_lbrr(packet.as_ptr(), len) > 0 }
}

pub fn packet_sample_count(packet: &[u8]) -> Result<usize, Error> {
    let len = packet_len(packet)?;
    // SAFETY: the packet is readable for len bytes.
    let n = check(unsafe {
        ffi::opus_packet_get_nb_samples(packet.as_ptr(), len, SAMPLE_RATE as i32)
    })?;
    if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&n) {
        return Err(Error::Invalid("invalid packet duration"));
    }
    Ok(n)
}

// Only requests whose variadic argument is a single C int belong here.
#[repr(i32)]
enum Setting {
    InbandFec = ffi::OPUS_SET_INBAND_FEC_REQUEST,
    LossPercent = ffi::OPUS_SET_PACKET_LOSS_PERC_REQUEST,
    Signal = ffi::OPUS_SET_SIGNAL_REQUEST,
    Channels = ffi::OPUS_SET_FORCE_CHANNELS_REQUEST,
    Bitrate = ffi::OPUS_SET_BITRATE_REQUEST,
}

pub struct Encoder {
    state: NonNull<ffi::OpusEncoder>,
    channels: Channels,
}

// SAFETY: libopus state has no thread affinity and is only accessed through &mut self.
unsafe impl Send for Encoder {}

impl Drop for Encoder {
    fn drop(&mut self) {
        // SAFETY: this is the sole owner of the encoder returned by opus_encoder_create.
        unsafe { ffi::opus_encoder_destroy(self.state.as_ptr()) }
    }
}

impl Encoder {
    fn new(channels: Channels, application: i32) -> Result<Self, Error> {
        let mut err = 0;
        // SAFETY: err is writable and libopus returns an owned encoder or null on failure.
        let state = unsafe {
            ffi::opus_encoder_create(
                SAMPLE_RATE as i32,
                channels as i32,
                application,
                &raw mut err,
            )
        };
        Ok(Self {
            state: NonNull::new(state).ok_or(Error::Libopus(err))?,
            channels,
        })
    }

    fn set(&mut self, setting: Setting, value: i32) -> Result<(), Error> {
        // SAFETY: the encoder is exclusive; Setting only permits integer setters.
        check(unsafe { ctl(self.state.as_ptr(), setting as i32, value) })?;
        Ok(())
    }

    pub fn voice() -> Result<Self, Error> {
        let mut encoder = Self::new(Channels::Mono, ffi::OPUS_APPLICATION_VOIP)?;
        encoder.set(Setting::InbandFec, 1)?;
        encoder.set(Setting::Signal, ffi::OPUS_SIGNAL_VOICE)?;
        Ok(encoder)
    }

    pub fn music() -> Result<Self, Error> {
        let mut encoder = Self::new(Channels::Stereo, ffi::OPUS_APPLICATION_AUDIO)?;
        encoder.set(Setting::Channels, Channels::Stereo as i32)?;
        Ok(encoder)
    }

    pub fn live(bitrate: i32) -> Result<Self, Error> {
        let mut encoder = Self::new(Channels::Stereo, ffi::OPUS_APPLICATION_AUDIO)?;
        encoder.set(Setting::Bitrate, bitrate)?;
        Ok(encoder)
    }

    pub fn set_packet_loss(&mut self, percent: i32) -> Result<(), Error> {
        self.set(Setting::LossPercent, percent)
    }

    pub fn encode_frame(&mut self, pcm: &[f32], out: &mut [u8]) -> Result<usize, Error> {
        if pcm.len() != FRAME_SAMPLES * self.channels as usize {
            return Err(Error::Invalid("expected one 20 ms PCM frame"));
        }
        if out.is_empty() {
            return Err(Error::Invalid("empty output buffer"));
        }
        let capacity =
            i32::try_from(out.len()).map_err(|_| Error::Invalid("output buffer too large"))?;
        // SAFETY: pcm holds one interleaved 20 ms frame and out has capacity writable bytes.
        check(unsafe {
            ffi::opus_encode_float(
                self.state.as_ptr(),
                pcm.as_ptr(),
                FRAME_SAMPLES as i32,
                out.as_mut_ptr(),
                capacity,
            )
        })
    }

    pub fn reset(&mut self) -> Result<(), Error> {
        // SAFETY: the state is exclusive and OPUS_RESET_STATE takes no argument.
        check(unsafe { ctl(self.state.as_ptr(), ffi::OPUS_RESET_STATE) })?;
        Ok(())
    }
}

pub struct Decoder {
    state: NonNull<ffi::OpusDecoder>,
    channels: Channels,
    scratch: Vec<f32>,
    celt_only: bool,
}

impl Drop for Decoder {
    fn drop(&mut self) {
        // SAFETY: this is the sole owner of the decoder returned by opus_decoder_create.
        unsafe { ffi::opus_decoder_destroy(self.state.as_ptr()) }
    }
}

impl Decoder {
    pub fn new(channels: Channels) -> Result<Self, Error> {
        let mut err = 0;
        // SAFETY: err is writable and libopus returns an owned decoder or null on failure.
        let state =
            unsafe { ffi::opus_decoder_create(SAMPLE_RATE as i32, channels as i32, &raw mut err) };
        Ok(Self {
            state: NonNull::new(state).ok_or(Error::Libopus(err))?,
            channels,
            scratch: vec![0.0; MAX_DECODED_SAMPLES * channels as usize],
            celt_only: false,
        })
    }

    pub fn channels(&self) -> Channels {
        self.channels
    }

    pub fn decode_packet(&mut self, packet: &[u8]) -> Result<&mut [f32], Error> {
        let n = self.decode(Some(packet), MAX_DECODED_SAMPLES, false)?;
        // The top TOC bit identifies CELT-only configurations (RFC 6716 §3.1).
        self.celt_only = packet[0] & 0x80 != 0;
        Ok(&mut self.scratch[..n])
    }

    /// Returns the audio and whether the next packet contributed in-band redundancy.
    pub fn recover(
        &mut self,
        next: Option<&[u8]>,
        expected_samples: usize,
    ) -> Result<(&mut [f32], bool), Error> {
        // libopus falls back to PLC after CELT-only audio or if the lost slot
        // cannot fit the next packet's first frame, even when it carries LBRR.
        let fec = match next {
            Some([]) => return Err(Error::Invalid("empty packet")),
            Some(packet) if !self.celt_only && has_fec(packet) => {
                // SAFETY: the nonempty packet contains the required TOC byte.
                let frame = unsafe {
                    ffi::opus_packet_get_samples_per_frame(packet.as_ptr(), SAMPLE_RATE as i32)
                };
                expected_samples >= check(frame)?
            }
            _ => false,
        };
        let n = self.decode(if fec { next } else { None }, expected_samples, fec)?;
        Ok((&mut self.scratch[..n], fec))
    }

    fn decode(&mut self, packet: Option<&[u8]>, samples: usize, fec: bool) -> Result<usize, Error> {
        if !(MIN_DECODED_SAMPLES..=MAX_DECODED_SAMPLES).contains(&samples)
            || !samples.is_multiple_of(MIN_DECODED_SAMPLES)
        {
            return Err(Error::Invalid("invalid decode duration"));
        }
        let (data, len) = match packet {
            Some(bytes) => (bytes.as_ptr(), packet_len(bytes)?),
            None => (std::ptr::null(), 0),
        };
        // SAFETY: input is readable for len bytes or null for PLC. The checked frame
        // length fits scratch, which has MAX_DECODED_SAMPLES slots per channel.
        let n = check(unsafe {
            ffi::opus_decode_float(
                self.state.as_ptr(),
                data,
                len,
                self.scratch.as_mut_ptr(),
                samples as i32,
                i32::from(fec),
            )
        })?;
        Ok(n * self.channels as usize)
    }

    pub fn reset(&mut self) -> Result<(), Error> {
        // SAFETY: the state is exclusive and OPUS_RESET_STATE takes no argument.
        check(unsafe { ffi::opus_decoder_ctl(self.state.as_ptr(), ffi::OPUS_RESET_STATE) })?;
        self.celt_only = false;
        Ok(())
    }
}

pub fn soft_clip_stereo(samples: &mut [[f32; 2]; FRAME_SAMPLES], memory: &mut [f32; 2]) {
    // SAFETY: input contains FRAME_SAMPLES stereo pairs with one history value per channel.
    unsafe {
        ffi::opus_pcm_soft_clip(
            samples.as_flattened_mut().as_mut_ptr(),
            FRAME_SAMPLES as i32,
            2,
            memory.as_mut_ptr(),
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn empty_packets_are_not_loss_concealment_requests() -> Result<(), Error> {
        let mut decoder = Decoder::new(Channels::Mono)?;
        assert_eq!(packet_channels(&[]), None);
        assert!(!has_fec(&[]));
        assert!(packet_sample_count(&[]).is_err());
        assert!(decoder.decode_packet(&[]).is_err());
        assert!(decoder.recover(Some(&[]), FRAME_SAMPLES).is_err());
        assert!(decoder.recover(None, MAX_DECODED_SAMPLES + 1).is_err());
        Ok(())
    }

    #[test]
    fn distinguishes_local_validation_from_libopus_errors() -> Result<(), Error> {
        let mut enc = Encoder::voice()?;
        assert!(matches!(
            enc.encode_frame(&[], &mut [0; 1]),
            Err(Error::Invalid(_))
        ));
        assert_eq!(
            enc.set_packet_loss(101),
            Err(Error::Libopus(ffi::OPUS_BAD_ARG))
        );
        Ok(())
    }

    #[test]
    fn live_stereo_uses_per_channel_frame_sizes() -> Result<(), Error> {
        let mut encoder = Encoder::live(128_000)?;
        let mut decoder = Decoder::new(Channels::Stereo)?;
        let mut packet = [0; 1200];
        let pcm = [0.1; FRAME_SAMPLES * 2];
        let mono = &pcm[..FRAME_SAMPLES];
        assert!(encoder.encode_frame(mono, &mut packet).is_err());
        let n = encoder.encode_frame(&pcm, &mut packet)?;
        assert_eq!(packet_sample_count(&packet[..n])?, FRAME_SAMPLES);
        assert_eq!(decoder.decode_packet(&packet[..n])?.len(), pcm.len());
        assert_eq!(decoder.recover(None, FRAME_SAMPLES)?.0.len(), pcm.len());
        Ok(())
    }

    #[test]
    fn opus_roundtrip_fec_and_plc_produce_valid_audio() -> Result<(), Error> {
        let mut enc = Encoder::voice()?;
        enc.set_packet_loss(5)?;
        let mut dec = Decoder::new(Channels::Mono)?;

        let mut pcm = [0.0f32; FRAME_SAMPLES];
        for (i, s) in pcm.iter_mut().enumerate() {
            *s = 0.35 * (2.0 * std::f32::consts::PI * 330.0 * i as f32 / SAMPLE_RATE as f32).sin();
        }

        let mut packet = [0u8; 1276];
        let n = enc.encode_frame(&pcm, &mut packet)?;
        let first = &packet[..n];
        assert_eq!(packet_sample_count(first)?, FRAME_SAMPLES);
        let mut plc = Decoder::new(Channels::Mono)?;
        plc.decode_packet(first)?;
        dec.decode_packet(first)?;

        // Lose the second frame, then repair it with the third before playing the third.
        enc.encode_frame(&pcm, &mut packet)?;
        let n = enc.encode_frame(&pcm, &mut packet)?;
        let third = &packet[..n];
        assert!(has_fec(third));
        let (repaired, used_fec) = dec.recover(Some(third), FRAME_SAMPLES)?;
        let (concealed, _) = plc.recover(None, FRAME_SAMPLES)?;
        assert!(used_fec);
        assert_eq!(repaired.len(), FRAME_SAMPLES);
        assert!(
            repaired
                .iter()
                .chain(concealed.iter())
                .all(|s| s.is_finite())
        );
        assert_ne!(repaired, concealed);
        assert_eq!(dec.decode_packet(third)?.len(), FRAME_SAMPLES);
        let (_, used_fec) = dec.recover(Some(third), FRAME_SAMPLES / 2)?;
        assert!(!used_fec);

        enc.set_packet_loss(0)?;
        enc.reset()?;
        for _ in 0..2 {
            let n = enc.encode_frame(&pcm, &mut packet)?;
            assert!(!has_fec(&packet[..n]));
        }
        Ok(())
    }
}
