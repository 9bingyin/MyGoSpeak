use std::{marker::PhantomData, rc::Rc, sync::mpsc::Sender};

use windows::{
    Foundation::TypedEventHandler,
    Media::{
        Core::MediaSource,
        Playback::{MediaPlayer, MediaPlayerAudioCategory, MediaPlayerFailedEventArgs},
        SpeechSynthesis::{SpeechSynthesisStream, SpeechSynthesizer},
    },
    Win32::System::WinRT::{RO_INIT_MULTITHREADED, RoInitialize, RoUninitialize},
};
use windows_future::IAsyncOperation;

use super::{matching_tag, missing_voice, select_voice, worker::Command};
use crate::mygo::Error;

impl From<windows::core::Error> for Error {
    fn from(err: windows::core::Error) -> Self {
        Self::Other {
            domain: "WinRT".into(),
            number: err.code().0.into(),
            message: err.to_string(),
        }
    }
}

pub(super) struct Apartment(PhantomData<Rc<()>>);

#[expect(
    unsafe_code,
    reason = "WinRT apartment initialization requires unsafe FFI"
)]
impl Apartment {
    pub fn enter() -> Result<Self, Error> {
        // SAFETY: the worker owns this initialization until exit.
        unsafe { RoInitialize(RO_INIT_MULTITHREADED) }?;
        Ok(Self(PhantomData))
    }
}

#[expect(unsafe_code, reason = "WinRT apartment teardown requires unsafe FFI")]
impl Drop for Apartment {
    fn drop(&mut self) {
        // SAFETY: this guard cannot leave the thread that successfully initialized WinRT.
        unsafe { RoUninitialize() };
    }
}

pub(super) struct Voice {
    synth: SpeechSynthesizer,
    pending: Option<IAsyncOperation<SpeechSynthesisStream>>,
    player: Option<MediaPlayer>,
    events: Sender<Command>,
}

impl Voice {
    pub fn new(events: Sender<Command>) -> Result<Self, Error> {
        Ok(Self {
            synth: SpeechSynthesizer::new()?,
            pending: None,
            player: None,
            events,
        })
    }

    pub fn set_language(&mut self, language: &str) -> Result<(), Error> {
        if matching_tag(language, &self.synth.Voice()?.Language()?.to_string_lossy()).is_some() {
            return Ok(());
        }
        let voices = SpeechSynthesizer::AllVoices()?;
        let candidates = (0..voices.Size()?).map(|i| {
            let voice = voices.GetAt(i)?;
            let tag = voice.Language()?.to_string_lossy();
            Ok::<_, windows::core::Error>((voice, tag))
        });
        let voice = select_voice(language, candidates)?.ok_or_else(|| missing_voice(language))?;
        self.synth.SetVoice(&voice)?;
        Ok(())
    }

    pub fn start(&mut self, id: u64, text: &str, volume: f64) -> Result<(), Error> {
        self.synth.Options()?.SetAudioVolume(volume)?;
        let operation = self.synth.SynthesizeTextToStreamAsync(&text.into())?;
        let events = self.events.clone();
        self.pending = Some(operation.clone());
        operation.when(move |result| {
            let _ = events.send(Command::Synthesized(id, result));
        })?;
        Ok(())
    }

    pub fn play(
        &mut self,
        id: u64,
        stream: windows::core::Result<SpeechSynthesisStream>,
    ) -> Result<(), Error> {
        self.pending = None;
        let stream = stream?;
        let source = MediaSource::CreateFromStream(&stream, &stream.ContentType()?)?;
        let player = self.player.insert(MediaPlayer::new()?);
        let events = self.events.clone();
        player.MediaEnded(&TypedEventHandler::new(move |_, _| {
            let _ = events.send(Command::Finished(id, Ok(())));
            Ok(())
        }))?;
        let events = self.events.clone();
        player.MediaFailed(
            &TypedEventHandler::<MediaPlayer, MediaPlayerFailedEventArgs>::new(move |_, args| {
                let error = match args.ok() {
                    Ok(args) => playback_error(args),
                    Err(err) => err.into(),
                };
                let _ = events.send(Command::Finished(id, Err(error)));
                Ok(())
            }),
        )?;
        player.SetAudioCategory(MediaPlayerAudioCategory::Speech)?;
        player.SetSource(&source)?;
        player.Play()?;
        Ok(())
    }

    pub fn stop(&mut self) -> Result<(), Error> {
        if let Some(operation) = self.pending.take() {
            operation.Cancel()?;
        } else if let Some(player) = self.player.take() {
            player.Close()?;
        }
        Ok(())
    }

    pub fn close(mut self) -> Result<(), Error> {
        combine(self.stop(), self.synth.Close().map_err(Error::from))
    }
}

fn playback_error(args: &MediaPlayerFailedEventArgs) -> Error {
    let mut message = args
        .ErrorMessage()
        .map(|s| s.to_string_lossy())
        .unwrap_or_default();
    let number = match args.ExtendedErrorCode() {
        Ok(hr) if hr.is_err() => {
            if message.is_empty() {
                return windows::core::Error::from_hresult(hr).into();
            }
            hr.0
        }
        _ => match args.Error() {
            Ok(kind) => {
                if message.is_empty() {
                    message = format!("{kind:?}");
                }
                kind.0
            }
            Err(err) if message.is_empty() => return err.into(),
            Err(err) => err.code().0,
        },
    };
    Error::Other {
        domain: "MediaPlayer".into(),
        number: number.into(),
        message,
    }
}

pub(super) fn combine(a: Result<(), Error>, b: Result<(), Error>) -> Result<(), Error> {
    match (a, b) {
        (Err(a), Err(b)) => Err(Error::other(format!("{a}; {b}"))),
        (one, Ok(())) | (Ok(()), one) => one,
    }
}
