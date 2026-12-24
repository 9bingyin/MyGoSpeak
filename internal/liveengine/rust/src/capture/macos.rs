use super::{RawCapture, RawFrame};
use crate::{
    error::LiveError,
    mygo::{CameraDevice, CaptureConfig, YUVFrameInfo},
};
use std::{
    ffi::{CStr, CString, c_char, c_int, c_void},
    sync::Mutex,
    time::Instant,
};

#[repr(C)]
struct CameraError {
    ctx: *mut c_void,
    set: unsafe extern "C" fn(*mut c_void, *const u8, usize),
}

unsafe extern "C" {
    fn le_cameras(
        ctx: *mut c_void,
        add: unsafe extern "C" fn(*mut c_void, *const c_char, *const c_char),
        err: CameraError,
    );
    fn le_camera_open(
        uid: *const c_char,
        fps: c_int,
        height: c_int,
        err: CameraError,
    ) -> *mut c_void;
    fn le_camera_next(
        camera: *mut c_void,
        timeout: c_int,
        dims: *mut c_int,
        paused: *mut c_int,
        err: CameraError,
    ) -> *mut c_void;
    fn le_camera_close(camera: *mut c_void);
    fn le_camera_read(image: *mut c_void, dst: *mut u8, len: usize) -> c_int;
    fn CVPixelBufferRelease(image: *mut c_void);
}

fn camera_call<T>(call: impl FnOnce(CameraError) -> T) -> Result<T, LiveError> {
    unsafe extern "C" fn set(ctx: *mut c_void, bytes: *const u8, len: usize) {
        let message = if len == 0 {
            String::new()
        } else {
            // SAFETY: borrow NSData's UTF-8 bytes before the autorelease pool drains.
            let data = unsafe { std::slice::from_raw_parts(bytes, len) };
            String::from_utf8_lossy(data).into_owned()
        };
        // SAFETY: the shim calls back synchronously and never retains ctx.
        unsafe { *ctx.cast::<Option<LiveError>>() = Some(LiveError::Backend(message)) };
    }

    let mut error: Option<LiveError> = None;
    let result = call(CameraError {
        ctx: (&raw mut error).cast(),
        set,
    });
    error.map_or(Ok(result), Err)
}

unsafe extern "C" fn add_camera(ctx: *mut c_void, id: *const c_char, name: *const c_char) {
    let string = |ptr: *const c_char| {
        if ptr.is_null() {
            return String::new();
        }
        // SAFETY: non-null NSString UTF8String pointers live through the callback.
        unsafe { CStr::from_ptr(ptr) }
            .to_string_lossy()
            .into_owned()
    };
    let id = string(id);
    if id.is_empty() {
        return;
    }
    // SAFETY: le_cameras borrows the vector exclusively for synchronous callbacks.
    let devices = unsafe { &mut *ctx.cast::<Vec<CameraDevice>>() };
    devices.push(CameraDevice {
        id,
        name: string(name),
    });
}

#[test]
fn camera_metadata_accepts_missing_names_but_requires_an_id() {
    let mut devices = Vec::<CameraDevice>::new();
    let ctx = (&raw mut devices).cast();
    // SAFETY: the vector is live and every non-null argument is a C string.
    unsafe {
        add_camera(ctx, std::ptr::null(), c"Invalid".as_ptr());
        add_camera(ctx, c"".as_ptr(), c"Invalid".as_ptr());
        add_camera(ctx, c"usb".as_ptr(), std::ptr::null());
    }
    assert_eq!(devices.len(), 1);
    assert_eq!(devices[0].id, "usb");
    assert_eq!(devices[0].name, "");
}

pub(crate) fn cameras() -> Result<Vec<CameraDevice>, LiveError> {
    let mut devices = Vec::new();
    // SAFETY: le_cameras retains neither the vector nor the callbacks.
    camera_call(|err| unsafe { le_cameras((&raw mut devices).cast(), add_camera, err) })?;
    Ok(devices)
}

struct Camera(*mut c_void);
// SAFETY: the owning mutex serializes polling and shutdown. AVFoundation
// delivers samples on a separate serial queue guarded by NSCondition.
unsafe impl Send for Camera {}
impl Drop for Camera {
    fn drop(&mut self) {
        // SAFETY: consumes the retained camera exactly once.
        unsafe { le_camera_close(self.0) };
    }
}

struct Capture {
    camera: Mutex<Option<Camera>>,
    start: Instant,
}

pub(super) fn open_capture(cfg: CaptureConfig) -> Result<Box<dyn RawCapture>, LiveError> {
    if cfg.kind != "camera"
        || cfg.target.is_empty()
        || !(1..=i64::from(i32::MAX)).contains(&cfg.fps)
        || cfg.max_height == 1
        || !(-1..=i64::from(i32::MAX)).contains(&cfg.max_height)
    {
        return Err(LiveError::Invalid("invalid camera configuration"));
    }
    let uid = CString::new(cfg.target).map_err(|_| LiveError::Invalid("invalid camera ID"))?;
    // SAFETY: uid and the error callback live through the call.
    let ptr = camera_call(|err| unsafe {
        le_camera_open(uid.as_ptr(), cfg.fps as c_int, cfg.max_height as c_int, err)
    })?;
    Ok(Box::new(Capture {
        camera: Mutex::new(Some(Camera(ptr))),
        start: Instant::now(),
    }))
}

impl RawCapture for Capture {
    fn close(&self) -> Result<(), LiveError> {
        self.camera
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .take();
        Ok(())
    }

    fn next_frame(&self, timeout_ms: i64) -> Result<Option<RawFrame>, LiveError> {
        let guard = self
            .camera
            .lock()
            .map_err(|_| LiveError::LockPoisoned("camera"))?;
        let camera = guard.as_ref().ok_or(LiveError::Closed("camera"))?;
        let mut dims = [0; 4];
        let mut paused = 0;
        // SAFETY: the guard keeps the session alive; returns a retained NV12 image.
        let image = camera_call(|err| unsafe {
            le_camera_next(
                camera.0,
                timeout_ms as c_int,
                dims.as_mut_ptr(),
                &raw mut paused,
                err,
            )
        })?;
        if image.is_null() {
            return Ok((paused != 0).then_some(RawFrame::Paused("camera")));
        }
        let [source_width, source_height, width, height] = dims.map(i64::from);
        Ok(Some(RawFrame::Gpu {
            frame: GpuFrame {
                image,
                width,
                height,
                pts_us: self.start.elapsed().as_micros() as i64,
            },
            source_width,
            source_height,
            color_info: "NV12 BT.709".into(),
        }))
    }

    fn backend_info(&self) -> Result<String, LiveError> {
        Ok("mac-avfoundation-camera".into())
    }
}

pub struct GpuFrame {
    image: *mut c_void,
    pub width: i64,
    pub height: i64,
    pub pts_us: i64,
}

// SAFETY: the retained CVPixelBuffer is immutable and CoreVideo retains are thread-safe.
unsafe impl Send for GpuFrame {}
// SAFETY: readers use only read-only CoreVideo locks or submit the image to VideoToolbox.
unsafe impl Sync for GpuFrame {}

impl Drop for GpuFrame {
    fn drop(&mut self) {
        // SAFETY: balances le_camera_next's retained image.
        unsafe { CVPixelBufferRelease(self.image) };
    }
}

impl GpuFrame {
    pub fn texture_raw(&self) -> *mut c_void {
        self.image
    }

    pub fn read_nv12(&self, dst: &mut [u8]) -> Result<YUVFrameInfo, LiveError> {
        let info = self.info();
        let size = info.y_len + info.u_len;
        if dst.len() < size as usize {
            return Ok(YUVFrameInfo {
                has_frame: false,
                required_bytes: size,
                ..info
            });
        }
        // SAFETY: the image has two NV12 planes and dst covers all packed rows.
        let status = unsafe { le_camera_read(self.image, dst.as_mut_ptr(), dst.len()) };
        if status != 0 {
            return Err(LiveError::Backend(format!("CVPixelBuffer read: {status}")));
        }
        Ok(info)
    }
}
