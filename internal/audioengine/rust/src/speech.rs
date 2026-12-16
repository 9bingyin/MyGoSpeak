use std::time::Duration;

use oxilangtag::LanguageTag;

use crate::mygo::Error;

#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "linux")]
pub use linux::make_speech;

#[cfg(target_os = "macos")]
mod macos;
#[cfg(windows)]
mod windows;
#[cfg(any(test, windows, target_os = "macos"))]
mod worker;
#[cfg(any(windows, target_os = "macos"))]
pub use worker::make_speech;

// Notifications are short, but allow for slow voices and long names.
// No backend guarantees a terminal event after an output device failure.
const COMPLETION_TIMEOUT: Duration = Duration::from_secs(20);

fn completion_timeout_error() -> std::io::Error {
    std::io::Error::new(std::io::ErrorKind::TimedOut, "speech completion timed out")
}

fn matching_tag<'a>(language: &str, tag: &'a str) -> Option<LanguageTag<&'a str>> {
    LanguageTag::parse(tag).ok().filter(|tag| {
        let primary = tag.primary_language();
        primary.eq_ignore_ascii_case(language)
            || (language == "zh" && primary.eq_ignore_ascii_case("cmn"))
    })
}

// Prefer the system voice first. Only break ties when enumerating alternatives.
fn select_voice<V, E>(
    language: &str,
    voices: impl Iterator<Item = Result<(V, String), E>>,
) -> Result<Option<V>, E> {
    let mut fallback = None;
    for entry in voices {
        let (voice, tag) = entry?;
        let Some(tag) = matching_tag(language, &tag) else {
            continue;
        };
        let region = tag.region().unwrap_or_default();
        let preferred = match language {
            "zh" => region.eq_ignore_ascii_case("CN") || region.eq_ignore_ascii_case("SG"),
            "en" => region.eq_ignore_ascii_case("US"),
            _ => true,
        };
        if preferred {
            return Ok(Some(voice));
        }
        fallback.get_or_insert(voice);
    }
    Ok(fallback)
}

fn speech_volume(text: &str, volume: f64) -> Option<f64> {
    if text.trim().is_empty() {
        return None;
    }
    Some(if volume.is_finite() {
        volume.clamp(0., 1.)
    } else {
        0.
    })
}

fn missing_voice(language: &str) -> Error {
    Error::other(format!("voice not found: {language}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn matches_system_voices_without_forcing_a_region() {
        assert!(matching_tag("zh", "cmn-Hans-CN").is_some());
        assert!(matching_tag("zh", "zh-TW").is_some());
        assert!(matching_tag("en", "EN-gb").is_some());
        assert!(matching_tag("zh", "en-US").is_none());
        assert!(matching_tag("en", "en_bad").is_none());
    }

    #[test]
    fn fallback_prefers_regions_then_keeps_system_order() -> Result<(), Error> {
        let voices = ["zh-HK", "cmn-sg", "zh-CN", "en-GB", "en-us", "en-US"];
        let find = |language| {
            select_voice(
                language,
                voices
                    .iter()
                    .map(|&tag| Ok::<_, Error>((tag, tag.to_owned()))),
            )
        };
        assert_eq!(find("zh")?, Some("cmn-sg"));
        assert_eq!(find("en")?, Some("en-us"));
        assert_eq!(find("fr")?, None);
        Ok(())
    }

    #[test]
    fn skips_blank_text_and_normalizes_volume() {
        assert_eq!(speech_volume(" \n", 1.), None);
        for value in [f64::NAN, f64::INFINITY, f64::NEG_INFINITY, -1.] {
            assert_eq!(speech_volume("hello", value), Some(0.));
        }
        assert_eq!(speech_volume("hello", 1.5), Some(1.));
        assert_eq!(speech_volume("hello", 0.5), Some(0.5));
    }
}
