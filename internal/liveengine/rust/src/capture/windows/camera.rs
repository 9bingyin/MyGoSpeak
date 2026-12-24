use std::time::Instant;
use windows::Win32::Media::MediaFoundation::{
    IMFAttributes, IMFSourceReader, MF_DEVSOURCE_ATTRIBUTE_FRIENDLY_NAME,
    MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE, MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_GUID,
    MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_SYMBOLIC_LINK, MF_E_NOTACCEPTING,
    MF_E_TRANSFORM_STREAM_CHANGE, MF_E_VIDEO_RECORDING_DEVICE_PREEMPTED, MF_MT_DEFAULT_STRIDE,
    MF_MT_FRAME_SIZE, MF_MT_MAJOR_TYPE, MF_MT_SUBTYPE, MF_SOURCE_READER_ENABLE_VIDEO_PROCESSING,
    MF_SOURCE_READER_FIRST_VIDEO_STREAM, MF_SOURCE_READERF_CURRENTMEDIATYPECHANGED,
    MF_SOURCE_READERF_ENDOFSTREAM, MF_SOURCE_READERF_ERROR,
    MF_SOURCE_READERF_NATIVEMEDIATYPECHANGED, MF_VERSION, MFCreateAttributes, MFCreateDeviceSource,
    MFCreateMediaType, MFCreateSourceReaderFromMediaSource, MFEnumDeviceSources,
    MFGetStrideForBitmapInfoHeader, MFMediaType_Video, MFSTARTUP_LITE, MFShutdown, MFStartup,
    MFVideoFormat_RGB32,
};
use windows::Win32::System::Com::CoTaskMemFree;

use super::{BgraFrame, LiveError};

pub(super) struct MfCameraCapture {
    reader: Option<IMFSourceReader>,
    restart_target: Option<String>,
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

fn camera_attributes() -> Result<IMFAttributes, LiveError> {
    // SAFETY: the caller initialized COM and Media Foundation on this thread.
    unsafe {
        let mut attr = None;
        MFCreateAttributes(&raw mut attr, 2)?;
        let attr = attr.ok_or(LiveError::Invalid("MFCreateAttributes returned None"))?;
        attr.SetGUID(
            &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE,
            &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_GUID,
        )?;
        Ok(attr)
    }
}

fn attribute(attrs: &IMFAttributes, key: &windows_core::GUID) -> Result<String, LiveError> {
    // SAFETY: GetStringLength excludes the trailing NUL.
    unsafe {
        let len = attrs.GetStringLength(key)? as usize;
        let mut value = vec![0; len + 1];
        attrs.GetString(key, &mut value, None)?;
        String::from_utf16(&value[..len]).map_err(|e| LiveError::Backend(e.to_string()))
    }
}

pub(crate) fn cameras() -> Result<Vec<crate::mygo::CameraDevice>, LiveError> {
    use windows::Win32::System::WinRT::{RO_INIT_MULTITHREADED, RoInitialize};
    // SAFETY: guards balance successful initializations. MF owns the array allocation;
    // release its COM references even if reading an attribute fails.
    unsafe {
        RoInitialize(RO_INIT_MULTITHREADED)?;
        let _apartment = super::Apartment(std::thread::current().id());
        MFStartup(MF_VERSION, MFSTARTUP_LITE)?;
        let _mf = MediaFoundation;
        let attr = camera_attributes()?;
        let mut devices = std::ptr::null_mut();
        let mut count = 0;
        MFEnumDeviceSources(&attr, &raw mut devices, &raw mut count)?;
        if devices.is_null() {
            return Ok(Vec::new());
        }
        let slice = std::slice::from_raw_parts_mut(devices, count as usize);
        let result = slice
            .iter()
            .flatten()
            .map(|device| {
                Ok(crate::mygo::CameraDevice {
                    id: attribute(
                        device,
                        &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_SYMBOLIC_LINK,
                    )?,
                    name: attribute(device, &MF_DEVSOURCE_ATTRIBUTE_FRIENDLY_NAME)?,
                })
            })
            .collect();
        std::ptr::drop_in_place(slice);
        CoTaskMemFree(Some(devices.cast()));
        result
    }
}

impl MfCameraCapture {
    pub(super) fn open(target: &str) -> Result<Self, LiveError> {
        if target.is_empty() || target.contains('\0') {
            return Err(LiveError::Invalid("invalid camera ID"));
        }
        // SAFETY: the caller initialized the opening thread's apartment.
        unsafe {
            MFStartup(MF_VERSION, MFSTARTUP_LITE)?;
            let mf = MediaFoundation;
            let attr = camera_attributes()?;
            attr.SetString(
                &MF_DEVSOURCE_ATTRIBUTE_SOURCE_TYPE_VIDCAP_SYMBOLIC_LINK,
                &windows_core::HSTRING::from(target),
            )?;
            let mut reader_attr: Option<IMFAttributes> = None;
            MFCreateAttributes(&raw mut reader_attr, 1)?;
            let reader_attr = reader_attr.ok_or(LiveError::Invalid("reader attr None"))?;
            reader_attr.SetUINT32(&MF_SOURCE_READER_ENABLE_VIDEO_PROCESSING, 1)?;

            let source = MFCreateDeviceSource(&attr)?;
            // Only a successfully created reader takes over source shutdown.
            let reader =
                MFCreateSourceReaderFromMediaSource(&source, &reader_attr).map_err(|err| {
                    match source.Shutdown() {
                        Ok(()) => LiveError::from(err),
                        Err(shutdown) => LiveError::Backend(format!("{err}\n{shutdown}")),
                    }
                })?;

            let mt = MFCreateMediaType()?;
            mt.SetGUID(&MF_MT_MAJOR_TYPE, &MFMediaType_Video)?;
            mt.SetGUID(&MF_MT_SUBTYPE, &MFVideoFormat_RGB32)?;
            reader.SetCurrentMediaType(MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32, None, &mt)?;

            let (width, height, stride) = Self::format(&reader)?;
            Ok(Self {
                reader: Some(reader),
                restart_target: Some(target.to_owned()),
                width,
                height,
                start: Instant::now(),
                info: format!("win-mf-camera {width}x{height}"),
                stride,
                _mf: mf,
            })
        }
    }

    fn format(reader: &IMFSourceReader) -> Result<(usize, usize, i32), LiveError> {
        // SAFETY: the reader is live on its opening thread.
        unsafe {
            let actual =
                reader.GetCurrentMediaType(MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32)?;
            if actual.GetGUID(&MF_MT_SUBTYPE)? != MFVideoFormat_RGB32 {
                return Err(LiveError::Invalid("camera no longer outputs RGB32"));
            }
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
            Ok((width, height, stride))
        }
    }

    pub(super) fn next_frame(&mut self) -> Result<Option<BgraFrame>, LiveError> {
        let mut flags = 0u32;
        let mut sample = None;
        // SAFETY: the reader was initialized for RGB32 and is used on its opening
        // thread. Row offsets and lengths are checked against the locked buffer
        // before reading, and the slices are consumed before Unlock.
        unsafe {
            let reader = self.reader.as_ref().ok_or(LiveError::Closed("camera"))?;
            if let Err(err) = reader.ReadSample(
                MF_SOURCE_READER_FIRST_VIDEO_STREAM.0 as u32,
                0,
                None,
                Some(&raw mut flags),
                None,
                Some(&raw mut sample),
            ) {
                // Never retry device invalidation, access denial or unknown driver errors.
                if !matches!(
                    err.code(),
                    MF_E_VIDEO_RECORDING_DEVICE_PREEMPTED
                        | MF_E_NOTACCEPTING
                        | MF_E_TRANSFORM_STREAM_CHANGE
                ) {
                    return Err(err.into());
                }
                let Some(target) = self.restart_target.take() else {
                    return Err(err.into());
                };
                drop(self.reader.take());
                if !cameras()?.iter().any(|device| device.id == target) {
                    return Err(err.into());
                }
                eprintln!("MF camera restarting: {err}");
                let mut next = Self::open(&target)?;
                next.start = self.start;
                next.restart_target = None;
                *self = next;
                return Ok(None);
            }
            if flags & MF_SOURCE_READERF_ERROR.0 as u32 != 0 {
                return Err(LiveError::Backend(format!(
                    "camera reader failed (flags={flags:#x})"
                )));
            }
            if flags & MF_SOURCE_READERF_ENDOFSTREAM.0 as u32 != 0 {
                return Err(LiveError::Closed("camera stream"));
            }
            if flags
                & (MF_SOURCE_READERF_CURRENTMEDIATYPECHANGED.0
                    | MF_SOURCE_READERF_NATIVEMEDIATYPECHANGED.0) as u32
                != 0
            {
                (self.width, self.height, self.stride) = Self::format(reader)?;
                self.info = format!("win-mf-camera {}x{}", self.width, self.height);
                // The accompanying sample can still belong to the previous layout.
                return Ok(None);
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
