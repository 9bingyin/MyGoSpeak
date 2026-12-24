use super::app::{Source, start_app_source};
use crate::error::LiveError;
use app_audio_capture::targets;
use std::collections::{HashMap, HashSet};

pub(super) struct Discovery {
    pub(super) pid: u32,
    pub(super) gains: HashMap<String, f32>,
}

impl Discovery {
    pub(super) fn open_new(&self, mut known: HashSet<String>) -> Result<Vec<Source>, LiveError> {
        let mut sources = Vec::new();
        let mut failures = Vec::new();
        for target in targets(self.pid)? {
            let id = target.logical_id();
            if !known.insert(id.to_owned()) || target.active_audio() == Some(false) {
                continue;
            }
            let gain = self.gains.get(id).copied().unwrap_or(1.0);
            match start_app_source(target, gain) {
                Ok(src) => sources.push(src),
                Err(err) => failures.push(err),
            }
        }
        if let Some(reason) = super::source_failure(failures, sources.is_empty())? {
            eprintln!("open application audio: {reason}");
        }
        Ok(sources)
    }
}
