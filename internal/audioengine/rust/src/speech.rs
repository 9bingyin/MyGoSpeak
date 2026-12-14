use std::sync::Arc;

use tts::{Backends, Tts};

use crate::mygo::{Error, Speech};

struct SystemSpeech(Tts);

pub fn make_speech() -> Result<Arc<dyn Speech>, Error> {
    #[cfg(windows)]
    let backend = Backends::WinRt;
    #[cfg(target_os = "macos")]
    let backend = Backends::AvFoundation;
    #[cfg(target_os = "linux")]
    let backend = Backends::SpeechDispatcher;
    Ok(Arc::new(SystemSpeech(
        Tts::new(backend).map_err(Error::other)?,
    )))
}

impl Speech for SystemSpeech {
    fn set_language(&self, language: String) -> Result<(), Error> {
        let voices = self.0.voices().map_err(Error::other)?;
        let voice = voices
            .iter()
            .filter(|v| {
                let primary = v.language().primary_language();
                primary.eq_ignore_ascii_case(&language) || (language == "zh" && primary == "cmn")
            })
            .min_by_key(|v| match language.as_str() {
                "zh" => !matches!(v.language().region(), Some("CN" | "SG")),
                "en" => v.language().region() != Some("US"),
                _ => false,
            })
            .ok_or_else(|| Error::other(tts::Error::VoiceNotFound(language)))?;
        self.0.set_voice(voice).map_err(Error::other)
    }

    fn speak(&self, text: String, volume: f64, interrupt: bool) -> Result<(), Error> {
        let min = self.0.min_volume().map_err(Error::other)?;
        let max = self.0.max_volume().map_err(Error::other)?;
        self.0
            .set_volume(min + (max - min) * volume.clamp(0., 1.) as f32)
            .map_err(Error::other)?;
        self.0.speak(&text, interrupt).map_err(Error::other)?;
        Ok(())
    }

    fn close(&self) -> Result<(), Error> {
        self.0.stop().map_err(Error::other)
    }
}
