use super::{scale::valid_plane, sys::*};
use crate::{
    error::LiveError,
    mygo::{EncodedPacket, VideoEncoderConfig},
};
use std::{
    ffi::{CString, c_char, c_int},
    ptr,
    sync::Mutex,
};

struct RawEncoder(*mut LeEncoder);
// SAFETY: LeEncoder is exclusively accessed under Mutex.
unsafe impl Send for RawEncoder {}

impl Drop for RawEncoder {
    fn drop(&mut self) {
        if !self.0.is_null() {
            // SAFETY: owns self.0 exclusively.
            unsafe { le_encoder_close(self.0) };
            self.0 = ptr::null_mut();
        }
    }
}

pub struct Encoder {
    inner: Mutex<Option<RawEncoder>>,
}

impl Encoder {
    pub fn open(cfg: VideoEncoderConfig) -> Result<Self, LiveError> {
        let codec = CString::new(cfg.codec).map_err(|_| LiveError::Invalid("invalid codec"))?;
        let backend =
            CString::new(cfg.backend).map_err(|_| LiveError::Invalid("invalid backend"))?;
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: valid CStrings and error buffer.
        let ptr = unsafe {
            le_encoder_open(
                codec.as_ptr(),
                backend.as_ptr(),
                cfg.width as c_int,
                cfg.height as c_int,
                cfg.fps as c_int,
                cfg.kbps as c_int,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if ptr.is_null() {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        Ok(Self {
            inner: Mutex::new(Some(RawEncoder(ptr))),
        })
    }
}

fn take_packets(list: &mut LePacketList) -> Vec<EncodedPacket> {
    let mut packets = Vec::with_capacity(list.count);
    if !list.items.is_null() && list.count > 0 {
        // SAFETY: list.items points to list.count initialized LePacketOut entries.
        let items = unsafe { std::slice::from_raw_parts(list.items, list.count) };
        for item in items {
            let data = if item.data.is_null() || item.size == 0 {
                Vec::new()
            } else {
                // SAFETY: item.data is valid for item.size bytes until le_packet_list_free.
                unsafe { std::slice::from_raw_parts(item.data, item.size) }.to_vec()
            };
            packets.push(EncodedPacket {
                data,
                pts_us: item.pts_us,
                keyframe: item.keyframe != 0,
            });
        }
    }
    // SAFETY: frees all C-allocated packet buffers and array.
    unsafe { le_packet_list_free(list) };
    packets
}

impl Encoder {
    pub fn close(&self) -> Result<(), LiveError> {
        let mut guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        *guard = None;
        Ok(())
    }

    pub fn encode_bgra(
        &self,
        width: i64,
        height: i64,
        stride: i64,
        data: Vec<u8>,
        pts_us: i64,
        force_keyframe: bool,
    ) -> Result<Vec<EncodedPacket>, LiveError> {
        if !valid_plane(width.saturating_mul(4), height, stride, data.len()) {
            return Err(LiveError::Invalid("invalid BGRA frame"));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("encoder"));
        };
        let mut out = LePacketList {
            items: ptr::null_mut(),
            count: 0,
        };
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated buffer bounds and exclusive access via Mutex.
        let rc = unsafe {
            le_encoder_encode_bgra(
                raw.0,
                width as c_int,
                height as c_int,
                stride as c_int,
                data.as_ptr(),
                pts_us,
                i32::from(force_keyframe),
                &mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        Ok(take_packets(&mut out))
    }

    pub fn encode_i420(
        &self,
        width: i64,
        height: i64,
        data: &[u8],
        pts_us: i64,
        force_keyframe: bool,
    ) -> Result<Vec<EncodedPacket>, LiveError> {
        if !(2..=16384).contains(&width)
            || !(2..=16384).contains(&height)
            || width % 2 != 0
            || height % 2 != 0
        {
            return Err(LiveError::Invalid("invalid I420 frame dimensions"));
        }
        let area = (width * height) as usize;
        if data.len() < area + area / 2 {
            return Err(LiveError::Invalid("truncated I420 frame"));
        }
        let guard = self
            .inner
            .lock()
            .map_err(|_| LiveError::LockPoisoned("encoder"))?;
        let Some(raw) = guard.as_ref() else {
            return Err(LiveError::Closed("encoder"));
        };
        let mut out = LePacketList {
            items: ptr::null_mut(),
            count: 0,
        };
        let mut err_buf = [0 as c_char; 256];
        // SAFETY: validated plane bounds and exclusive access via Mutex.
        let rc = unsafe {
            le_encoder_encode_i420(
                raw.0,
                width as c_int,
                height as c_int,
                data.as_ptr(),
                width as c_int,
                data[area..].as_ptr(),
                (width / 2) as c_int,
                data[area + area / 4..].as_ptr(),
                (width / 2) as c_int,
                pts_us,
                i32::from(force_keyframe),
                &mut out,
                err_buf.as_mut_ptr(),
                err_buf.len(),
            )
        };
        if rc < 0 {
            return Err(LiveError::Backend(c_err_string(&err_buf)));
        }
        Ok(take_packets(&mut out))
    }
}
