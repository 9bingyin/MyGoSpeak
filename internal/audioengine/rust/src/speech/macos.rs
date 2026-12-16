use std::sync::mpsc::Sender;

use objc2::{
    AllocAnyThread, DefinedClass, define_class, msg_send,
    rc::{Retained, autoreleasepool},
    runtime::ProtocolObject,
};
use objc2_avf_audio::{
    AVSpeechBoundary, AVSpeechSynthesisVoice, AVSpeechSynthesizer, AVSpeechSynthesizerDelegate,
    AVSpeechUtterance,
};
use objc2_foundation::{NSObject, NSObjectProtocol, NSString};

use super::{matching_tag, missing_voice, select_voice, worker::Command};
use crate::mygo::Error;

struct Completion {
    id: u64,
    events: Sender<Command>,
}

define_class!(
    #[unsafe(super(NSObject))]
    #[name = "MyGoSpeakSpeechDelegate"]
    #[ivars = Completion]
    struct Delegate;

    // SAFETY: NSObject supplies the protocol implementation.
    unsafe impl NSObjectProtocol for Delegate {}

    // SAFETY: both signatures match AVSpeechSynthesizerDelegate; no Objective-C
    // object crosses threads, including when AVFoundation calls on a private queue.
    unsafe impl AVSpeechSynthesizerDelegate for Delegate {
        #[unsafe(method(speechSynthesizer:didFinishSpeechUtterance:))]
        fn finished(&self, _: &AVSpeechSynthesizer, _: &AVSpeechUtterance) {
            let state = self.ivars();
            let _ = state.events.send(Command::Finished(state.id, Ok(())));
        }

        #[unsafe(method(speechSynthesizer:didCancelSpeechUtterance:))]
        fn canceled(&self, _: &AVSpeechSynthesizer, _: &AVSpeechUtterance) {
            let state = self.ivars();
            let _ = state
                .events
                .send(Command::Finished(state.id, Err(Error::Canceled)));
        }
    }
);

pub(super) struct Voice {
    synth: Retained<AVSpeechSynthesizer>,
    selected: Option<Retained<AVSpeechSynthesisVoice>>,
    delegate: Option<Retained<Delegate>>,
    events: Sender<Command>,
}

#[expect(
    unsafe_code,
    reason = "AVSpeechSynthesizer Objective-C bindings require unsafe"
)]
impl Voice {
    pub fn new(events: Sender<Command>) -> Self {
        // SAFETY: only the speech worker creates, uses and releases the synthesizer.
        let synth = autoreleasepool(|_| unsafe { AVSpeechSynthesizer::new() });
        Self {
            synth,
            selected: None,
            delegate: None,
            events,
        }
    }

    pub fn set_language(&mut self, language: &str) -> Result<(), Error> {
        self.selected = Some(autoreleasepool(|_| {
            let tag = NSString::from_str(language);
            let language_tag = |voice: &Retained<AVSpeechSynthesisVoice>| {
                // SAFETY: voice is retained throughout the property access.
                unsafe { voice.language() }.to_string()
            };
            for requested in [None, Some(&*tag)] {
                // SAFETY: nil requests the system default, otherwise the NSString is live.
                let voice = unsafe { AVSpeechSynthesisVoice::voiceWithLanguage(requested) };
                if let Some(voice) =
                    voice.filter(|v| matching_tag(language, &language_tag(v)).is_some())
                {
                    return Ok(voice);
                }
            }
            // SAFETY: retain the system list while matching aliases such as cmn.
            let voices = unsafe { AVSpeechSynthesisVoice::speechVoices() };
            let candidates = voices.iter().map(|voice| {
                let tag = language_tag(&voice);
                Ok::<_, Error>((voice, tag))
            });
            select_voice(language, candidates)?.ok_or_else(|| missing_voice(language))
        })?);
        Ok(())
    }

    #[expect(clippy::unnecessary_wraps, reason = "matches platform Voice interface")]
    pub fn start(&mut self, id: u64, text: &str, volume: f64) -> Result<(), Error> {
        autoreleasepool(|_| {
            let delegate = Delegate::alloc().set_ivars(Completion {
                id,
                events: self.events.clone(),
            });
            // SAFETY: initialize the allocated NSObject exactly once after setting its ivars.
            let delegate: Retained<Delegate> = unsafe { msg_send![super(delegate), init] };
            let text = NSString::from_str(text);
            // SAFETY: initialize a fresh utterance with a live NSString.
            let utterance =
                unsafe { AVSpeechUtterance::initWithString(AVSpeechUtterance::alloc(), &text) };
            // SAFETY: AVFoundation holds the delegate weakly, so retain it until completion.
            unsafe {
                self.synth
                    .setDelegate(Some(ProtocolObject::from_ref(&*delegate)));
                self.delegate = Some(delegate);
                utterance.setVoice(self.selected.as_deref());
                utterance.setVolume(volume as f32);
                self.synth.speakUtterance(&utterance);
            }
        });
        Ok(())
    }

    pub fn close(self) -> Result<(), Error> {
        // SAFETY: the synthesizer is live and confined to the current worker.
        let stopped = autoreleasepool(|_| unsafe {
            self.synth.setDelegate(None);
            self.synth
                .stopSpeakingAtBoundary(AVSpeechBoundary::Immediate)
                || !self.synth.isSpeaking()
        });
        if !stopped {
            return Err(Error::other("AVSpeechSynthesizer did not stop"));
        }
        Ok(())
    }
}
