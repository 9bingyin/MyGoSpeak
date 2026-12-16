use std::time::Instant;
use windows::Win32::Media::MediaFoundation::{
    IMFAttributes, IMFMediaSource, IMFSourceReader, MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE,
    MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_GUID, MF_MT_DEFAULT_STRIDE, MF_MT_FRAME_SIZE,
    MF_MT_MAJOR_TYPE, MF_MT_SUBTYPE, MF_SOURCE_READER_ENABLE_VIDEO_PROCESSING,
    MF_SOURCE_READER_FIRST_VIDEO_STREAM, MF_SOURCE_READERF_CURRENTMEDIATYPECHANGED,
    MF_SOURCE_READERF_ENDOFSTREAM, MF_SOURCE_READERF_ERROR, MF_VERSION, MFCreateAttributes,
    MFCreateMediaType, MFCreateSourceReaderFromMediaSource, MFEnumDeviceSources,
    MFGetStrideForBitmapInfoHeader, MFMediaType_Video, MFSTARTUP_LITE, MFShutdown, MFStartup,
    MFVideoFormat_RGB32,
};
use windows::Win32::System::Com::CoTaskMemFree;

use super::{BgraFrame, LiveError};

pub(super) struct MfCameraCapture {
    reader: IMFSourceReader,
    width: usize,
    height: usize,
    pub(super) start: Instant,
    pub(super) info: String,
    stride: i32,
    _mf: MediaFoundation,
}

// SAFETY: the reader is owned exclusively by the capture mutex; the enclosing
// apartment guard restricts frame reads and explicit close to the opening thread.
unsafe impl Send for MfCameraCapture {}

struct MediaFoundation;
impl Drop for MediaFoundation {
    fn drop(&mut self) {
        // SAFETY: this guard is created only after MFStartup succeeds, and outlives the reader.
        unsafe {
            let _ = MFShutdown();
        }
    }
}

impl MfCameraCapture {
    pub(super) fn open() -> Result<Self, LiveError> {
        // SAFETY: the caller initialized the opening thread's apartment. The MF
        // out-pointers are writable, and MFEnumDeviceSources supplies count initialized
        // COM references in an array that is freed with CoTaskMemFree.
        unsafe {
            MFStartup(MF_VERSION, MFSTARTUP_LITE)?;
            let mf = MediaFoundation;

            let mut attr: Option<IMFAttributes> = None;
            MFCreateAttributes(&raw mut attr, 1)?;
            let attr = attr.ok_or(LiveError::Invalid("MFCreateAttributes returned None"))?;
            attr.SetGUID(
                &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE,
                &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_GUID,
            )?;

            let mut devices = std::ptr::null_mut();
            let mut count = 0u32;
            MFEnumDeviceSources(&attr, &raw mut devices, &raw mut count)?;
            if devices.is_null() {
                return Err(LiveError::Invalid("no available camera device"));
            }
            let slice = std::slice::from_raw_parts_mut(devices, count as usize);
            let activate = slice.first_mut().and_then(Option::take);
            // Release every other activation object before freeing the COM-owned array.
            std::ptr::drop_in_place(slice);
            CoTaskMemFree(Some(devices.cast()));
            let activate = activate.ok_or(LiveError::Invalid("no available camera device"))?;

            let source: IMFMediaSource = activate.ActivateObject()?;

            let mut reader_attr: Option<IMFAttributes> = None;
            MFCreateAttributes(&raw mut reader_attr, 1)?;
            let reader_attr = reader_attr.ok_or(LiveError::Invalid("reader attr None"))?;
            reader_attr.SetUINT32(&MF_SOURCE_READER_ENABLE_VIDEO_PROCESSING, 1)?;

            let reader = MFCreateSourceReaderFromMediaSource(&source, &reader_attr)?;

            let mt = MFCreateMediaType()?;
            mt.SetGUID(&MF_MT_MAJOR_TYPE, &MFMediaType_Video)?;
            mt.SetGUID(&MF_MT_SUBTYPE, &MFVideoFormat_RGB32)?;
            reader.SetCurrentMediaType(MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32, None, &mt)?;

            let actual =
                reader.GetCurrentMediaType(MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32)?;
            let packed = actual.GetUINT64(&MF_MT_FRAME_SIZE)?;
            let width = (packed >> 32) as usize;
            let height = (packed & 0xffff_ffff) as usize;
            if width == 0 || height == 0 || width > 16384 || height > 16384 {
                return Err(LiveError::Backend(format!(
                    "invalid camera dimensions: {width}x{height}"
                )));
            }
            let stride = match actual.GetUINT32(&MF_MT_DEFAULT_STRIDE) {
                Ok(s) => s as i32,
                Err(_) => MFGetStrideForBitmapInfoHeader(MFVideoFormat_RGB32.data1, width as u32)?,
            };
            Ok(Self {
                reader,
                width,
                height,
                start: Instant::now(),
                info: format!("win-mf-camera {width}x{height}"),
                stride,
                _mf: mf,
            })
        }
    }

    pub(super) fn next_frame(&mut self) -> Result<Option<BgraFrame>, LiveError> {
        let mut flags = 0u32;
        let mut sample = None;
        // SAFETY: the reader was initialized for RGB32 and is used on its opening
        // thread. Row offsets and lengths are checked against the locked buffer
        // before reading, and the slices are consumed before Unlock.
        unsafe {
            self.reader.ReadSample(
                MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32,
                0,
                None,
                Some(&raw mut flags),
                None,
                Some(&raw mut sample),
            )?;
            if flags
                & (MF_SOURCE_READERF_ENDOFSTREAM.0
                    | MF_SOURCE_READERF_ERROR.0
                    | MF_SOURCE_READERF_CURRENTMEDIATYPECHANGED.0) as u32
                != 0
            {
                return Err(LiveError::Backend(format!(
                    "camera disconnected or changed format (flags={flags:#x})"
                )));
            }
            let Some(sample) = sample else {
                return Ok(None);
            };
            let buf = sample.ConvertToContiguousBuffer()?;
            let mut ptr = std::ptr::null_mut();
            let mut cur_len = 0u32;
            buf.Lock(&raw mut ptr, None, Some(&raw mut cur_len))?;
            let row_bytes = self.width * 4;
            let stride = self.stride.unsigned_abs() as usize;
            let valid = !ptr.is_null()
                && stride >= row_bytes
                && stride
                    .checked_mul(self.height - 1)
                    .and_then(|offset| offset.checked_add(row_bytes))
                    .is_some_and(|len| len <= cur_len as usize);
            if !valid {
                let _ = buf.Unlock();
                return Err(LiveError::Invalid(
                    "camera buffer does not match its format",
                ));
            }
            let mut data = Vec::with_capacity(row_bytes * self.height);
            for y in 0..self.height {
                let row = if self.stride < 0 {
                    self.height - y - 1
                } else {
                    y
                };
                data.extend_from_slice(std::slice::from_raw_parts(
                    ptr.add(row * stride),
                    row_bytes,
                ));
            }
            let _ = buf.Unlock();
            Ok(Some(BgraFrame {
                width: self.width as i64,
                height: self.height as i64,
                stride: row_bytes as i64,
                data,
                pts_us: self.start.elapsed().as_micros() as i64,
                color_info: self.info.clone(),
            }))
        }
    }
}
