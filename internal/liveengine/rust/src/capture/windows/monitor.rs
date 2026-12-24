use super::LiveError;
use windows::Win32::Graphics::Gdi::{
    DISPLAY_DEVICE_ACTIVE, DISPLAY_DEVICEW, EnumDisplayDevicesW, GetMonitorInfoW, HMONITOR,
    MONITORINFOEXW,
};
use windows_core::PCWSTR;

#[derive(Clone)]
pub(super) struct Monitor {
    pub(super) handle: usize,
    identity: String,
}

impl Monitor {
    pub(super) fn parse(target: &str) -> Result<Self, LiveError> {
        let (raw, expected) = target
            .split_once('|')
            .ok_or(LiveError::Invalid("missing monitor identity"))?;
        let handle = raw
            .parse::<usize>()
            .ok()
            .filter(|h| *h != 0)
            .ok_or(LiveError::Invalid("invalid HMONITOR"))?;
        let identity = Self::identity(handle)?;
        if expected != identity {
            return Err(LiveError::Closed("shared monitor"));
        }
        Ok(Self { handle, identity })
    }

    pub(super) fn check(&self) -> Result<(), LiveError> {
        if Self::identity(self.handle)? != self.identity {
            return Err(LiveError::Closed("shared monitor"));
        }
        Ok(())
    }

    fn identity(handle: usize) -> Result<String, LiveError> {
        const EDD_GET_DEVICE_INTERFACE_NAME: u32 = 1;
        let mut info = MONITORINFOEXW::default();
        info.monitorInfo.cbSize = size_of::<MONITORINFOEXW>() as u32;
        let mut ids = Vec::new();
        // SAFETY: both output structures have their full Win32 sizes and szDevice is NUL-terminated.
        unsafe {
            if !GetMonitorInfoW(HMONITOR(handle as *mut _), &raw mut info.monitorInfo).as_bool() {
                return Err(LiveError::Closed("shared monitor"));
            }
            for index in 0.. {
                let mut device = DISPLAY_DEVICEW {
                    cb: size_of::<DISPLAY_DEVICEW>() as u32,
                    ..Default::default()
                };
                if !EnumDisplayDevicesW(
                    PCWSTR(info.szDevice.as_ptr()),
                    index,
                    &raw mut device,
                    EDD_GET_DEVICE_INTERFACE_NAME,
                )
                .as_bool()
                {
                    break;
                }
                if device.StateFlags.contains(DISPLAY_DEVICE_ACTIVE) {
                    let len = device
                        .DeviceID
                        .iter()
                        .position(|&v| v == 0)
                        .unwrap_or(device.DeviceID.len());
                    if len == 0 {
                        return Err(LiveError::Closed("shared monitor"));
                    }
                    ids.push(String::from_utf16_lossy(&device.DeviceID[..len]));
                }
            }
        }
        if ids.is_empty() {
            return Err(LiveError::Closed("shared monitor"));
        }
        Ok(ids.join("|"))
    }
}
