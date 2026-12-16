use std::sync::{
    Arc, Mutex,
    mpsc::{self, RecvTimeoutError, Sender},
};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

#[cfg(target_os = "macos")]
use super::macos::Voice;
#[cfg(windows)]
use super::windows::{Apartment, Voice};
use crate::mygo::{Error, Speech};
#[cfg(all(test, target_os = "linux"))]
use tests::Voice;

type Reply = Sender<Result<(), Error>>;

pub(super) enum Command {
    Language(String, Reply),
    Speak(String, f64, Reply),
    #[cfg(windows)]
    Synthesized(
        u64,
        windows::core::Result<windows::Media::SpeechSynthesis::SpeechSynthesisStream>,
    ),
    Finished(u64, Result<(), Error>),
    Close,
}

// Only the worker owns the platform objects. The caller keeps the notification backlog.
struct Worker {
    tx: Sender<Command>,
    thread: Mutex<Option<JoinHandle<Result<(), Error>>>>,
}

pub fn make_speech() -> Result<Arc<dyn Speech>, Error> {
    Ok(Arc::new(start_worker(super::COMPLETION_TIMEOUT)?))
}

fn start_worker(completion_timeout: Duration) -> Result<Worker, Error> {
    let (tx, rx) = mpsc::channel();
    let (ready, started) = mpsc::channel();
    let events = tx.clone();
    let thread = thread::Builder::new()
        .name("audioengine-speech".into())
        .spawn(move || {
            #[cfg(windows)]
            let _apartment = Apartment::enter()?;
            #[cfg(windows)]
            let mut voice = Voice::new(events)?;
            #[cfg(not(windows))]
            let mut voice = Voice::new(events);
            let _ = ready.send(());
            let mut active: Option<(Reply, Instant)> = None;
            let mut generation = 0;
            let stopped = loop {
                // Synthesizing, playing and ignoring late events share one deadline.
                let incoming = match &active {
                    Some((_, started)) => completion_timeout
                        .checked_sub(started.elapsed())
                        .ok_or(RecvTimeoutError::Timeout)
                        .and_then(|remaining| rx.recv_timeout(remaining)),
                    None => rx.recv().map_err(RecvTimeoutError::from),
                };
                let command = match incoming {
                    Ok(command) => command,
                    Err(RecvTimeoutError::Disconnected) => break Error::Closed,
                    Err(RecvTimeoutError::Timeout) => {
                        break Error::other(super::completion_timeout_error());
                    }
                };
                let result = match command {
                    Command::Language(language, reply) => {
                        let _ = reply.send(voice.set_language(&language));
                        continue;
                    }
                    Command::Speak(text, volume, reply) => {
                        if active.is_some() {
                            let _ = reply.send(Err(Error::other("speech already in progress")));
                            continue;
                        }
                        generation += 1;
                        active = Some((reply, Instant::now()));
                        match voice.start(generation, &text, volume) {
                            Ok(()) => continue,
                            Err(err) => Err(err),
                        }
                    }
                    #[cfg(windows)]
                    Command::Synthesized(id, _) if id != generation || active.is_none() => continue,
                    #[cfg(windows)]
                    Command::Synthesized(id, stream) => match voice.play(id, stream) {
                        Ok(()) => continue,
                        Err(err) => Err(err),
                    },
                    Command::Finished(id, result) if id == generation => result,
                    Command::Finished(..) => continue,
                    Command::Close => break Error::Canceled,
                };
                if let Some((reply, _)) = active.take() {
                    #[cfg(windows)]
                    let result = super::windows::combine(result, voice.stop());
                    let _ = reply.send(result);
                }
            };
            if let Some((reply, _)) = active {
                let _ = reply.send(Err(stopped));
            }
            voice.close()
        })
        .map_err(Error::other)?;
    let worker = Worker {
        tx,
        thread: Mutex::new(Some(thread)),
    };
    if started.recv().is_err() {
        worker.close()?;
        return Err(Error::Closed);
    }
    Ok(worker)
}

impl Worker {
    fn request(&self, command: impl FnOnce(Reply) -> Command) -> Result<(), Error> {
        let (tx, rx) = mpsc::channel();
        self.tx.send(command(tx)).map_err(|_| Error::Closed)?;
        rx.recv().map_err(|_| Error::Closed)?
    }
}

impl Speech for Worker {
    fn set_language(&self, language: String) -> Result<(), Error> {
        self.request(|reply| Command::Language(language, reply))
    }

    fn speak(&self, text: String, volume: f64) -> Result<(), Error> {
        let Some(volume) = super::speech_volume(&text, volume) else {
            return Ok(());
        };
        self.request(|reply| Command::Speak(text, volume, reply))
    }

    fn close(&self) -> Result<(), Error> {
        let Some(thread) = self.thread.lock().map_err(Error::other)?.take() else {
            return Ok(());
        };
        let _ = self.tx.send(Command::Close);
        thread
            .join()
            .map_err(|_| Error::other("speech worker panicked"))?
    }
}

impl Drop for Worker {
    fn drop(&mut self) {
        if let Err(err) = self.close() {
            eprintln!("{err}");
        }
    }
}

#[cfg(all(test, target_os = "linux"))]
mod tests {
    use super::*;

    pub(super) struct Voice(Sender<Command>);

    impl Voice {
        pub fn new(events: Sender<Command>) -> Self {
            Self(events)
        }

        #[expect(
            clippy::unused_self,
            clippy::unnecessary_wraps,
            reason = "matches platform Voice interface"
        )]
        pub fn set_language(&mut self, _: &str) -> Result<(), Error> {
            Ok(())
        }

        pub fn start(&mut self, id: u64, text: &str, _: f64) -> Result<(), Error> {
            let finish = |id, result| {
                self.0
                    .send(Command::Finished(id, result))
                    .map_err(Error::other)
            };
            match text {
                "fail" => finish(id, Err(Error::other("playback failed"))),
                "next" => {
                    finish(id - 1, Err(Error::other("late failure")))?;
                    finish(id, Ok(()))
                }
                _ => Ok(()),
            }
        }

        #[expect(
            clippy::unused_self,
            clippy::unnecessary_wraps,
            reason = "matches platform Voice interface"
        )]
        pub fn close(self) -> Result<(), Error> {
            Ok(())
        }
    }

    #[test]
    fn close_cancels_active_speech_without_waiting_for_a_callback() -> Result<(), Error> {
        let worker = start_worker(super::super::COMPLETION_TIMEOUT)?;
        let (tx, rx) = mpsc::channel();
        worker
            .tx
            .send(Command::Speak("pending".into(), 1., tx))
            .map_err(Error::other)?;
        assert!(matches!(
            worker.speak("busy".into(), 1.),
            Err(Error::Other { .. })
        ));
        worker.close()?;
        assert!(matches!(rx.recv(), Ok(Err(Error::Canceled))));
        Ok(())
    }

    #[test]
    fn missing_completion_times_out_and_shuts_down_the_worker() -> Result<(), Error> {
        let worker = start_worker(Duration::from_millis(50))?;
        let (tx, rx) = mpsc::channel();
        worker
            .tx
            .send(Command::Speak("pending".into(), 1., tx))
            .map_err(Error::other)?;
        let result = rx.recv_timeout(Duration::from_secs(2));
        worker.close()?;
        assert!(
            matches!(result, Ok(Err(Error::Other { message, .. })) if message.contains("timed out"))
        );
        assert!(matches!(
            worker.speak("next".into(), 1.),
            Err(Error::Closed)
        ));
        Ok(())
    }

    #[test]
    fn failed_and_late_events_do_not_affect_the_next_utterance() -> Result<(), Error> {
        let voice = make_speech()?;
        assert!(
            matches!(voice.speak("fail".into(), 1.), Err(Error::Other { message, .. }) if message == "playback failed")
        );
        voice.speak("next".into(), 1.)?;
        voice.close()?;
        voice.close()?;
        assert!(matches!(voice.speak("next".into(), 1.), Err(Error::Closed)));
        Ok(())
    }
}
