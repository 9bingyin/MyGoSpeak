use std::io::ErrorKind;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use ssip_client_async::{
    Client, ClientError, ClientId, ClientName, ClientScope, EventType, MessageScope,
    NotificationType, OK_CANCELED, OK_CLIENT_NAME_SET, OK_GET, OK_LANGUAGE_SET,
    OK_NOTIFICATION_SET, OK_RECEIVING_DATA, OK_VOICE_SET, OK_VOLUME_SET,
    fifo::synchronous::{Builder, UnixStream},
};

use super::{matching_tag, missing_voice, select_voice, speech_volume};
use crate::mygo::{Error, Speech};

impl From<ClientError> for Error {
    fn from(err: ClientError) -> Self {
        let number = match &err {
            ClientError::Io(e) => e.raw_os_error().unwrap_or_default().into(),
            ClientError::Ssip(status) => status.code.into(),
            ClientError::UnexpectedStatus(code) => (*code).into(),
            _ => 0,
        };
        Self::Other {
            domain: "SSIP".into(),
            number,
            message: err.to_string(),
        }
    }
}

type Connection = Client<UnixStream>;

struct Synthesizer {
    client: Mutex<Option<Connection>>,
    control: Mutex<Option<Control>>,
    completion_timeout: Duration,
}

struct Control {
    socket: Connection,
    uid: ClientId,
    playing: bool,
}

pub fn make_speech() -> Result<Arc<dyn Speech>, Error> {
    connect(
        Builder::new().timeout(Duration::from_secs(2)),
        super::COMPLETION_TIMEOUT,
    )
}

fn connect(builder: &Builder, completion_timeout: Duration) -> Result<Arc<dyn Speech>, Error> {
    let mut client = builder.build().map_err(ClientError::Io)?;
    // Open both sockets before querying the ID: never reconnect to a restarted
    // dispatcher and accidentally cancel a different client with a reused ID.
    let socket = builder.build().map_err(ClientError::Io)?;
    client
        .set_client_name(ClientName::new("mygospeak", "mygospeak"))?
        .check_status(OK_CLIENT_NAME_SET)?;
    for event in [NotificationType::End, NotificationType::Cancel] {
        client
            .set_notification(event, true)?
            .check_status(OK_NOTIFICATION_SET)?;
    }
    let uid = client.history_get_client_id()?.receive_client_id()?;
    Ok(Arc::new(Synthesizer {
        client: Mutex::new(Some(client)),
        completion_timeout,
        control: Mutex::new(Some(Control {
            socket,
            uid,
            playing: false,
        })),
    }))
}

fn data_lines(text: &str) -> Vec<String> {
    // SSIP terminates a message with a single dot on its own line.
    text.lines()
        .map(|line| {
            if line.starts_with('.') {
                format!(".{line}")
            } else {
                line.to_owned()
            }
        })
        .collect()
}

impl Synthesizer {
    fn request<T>(
        &self,
        run: impl FnOnce(&mut Connection) -> Result<T, ClientError>,
    ) -> Result<T, Error> {
        let mut slot = self.client.lock().map_err(Error::other)?;
        let client = slot.as_mut().ok_or(Error::Closed)?;
        let result = run(client);
        // A late response must never be interpreted as the reply to a later command.
        if matches!(&result, Err(err) if !matches!(err, ClientError::Ssip(_))) {
            *slot = None;
        }
        Ok(result?)
    }
}

impl Speech for Synthesizer {
    fn set_language(&self, language: String) -> Result<(), Error> {
        let found = self.request(|client| {
            let current = client.get_language()?.receive_string(OK_GET)?;
            if matching_tag(&language, &current).is_some() {
                return Ok(true);
            }
            // The dispatcher can switch output modules when the language changes.
            client
                .set_language(ClientScope::Current, &language)?
                .check_status(OK_LANGUAGE_SET)?;
            let voices = client.list_synthesis_voices()?.receive_synthesis_voices()?;
            let candidates = voices
                .into_iter()
                .filter_map(|v| v.language.map(|tag| Ok::<_, ClientError>((v.name, tag))));
            let Some(name) = select_voice(&language, candidates)? else {
                return Ok(false);
            };
            client
                .set_synthesis_voice(ClientScope::Current, &name)?
                .check_status(OK_VOICE_SET)?;
            Ok(true)
        })?;
        if !found {
            return Err(missing_voice(&language));
        }
        Ok(())
    }

    fn speak(&self, text: String, volume: f64) -> Result<(), Error> {
        let Some(volume) = speech_volume(&text, volume) else {
            return Ok(());
        };
        // Serialize submission with close, but leave the control socket free
        // while waiting for the terminal event on the speech socket.
        let mut control = self.control.lock().map_err(Error::other)?;
        if control.as_ref().ok_or(Error::Closed)?.playing {
            return Err(Error::other("speech already in progress"));
        }
        let result = self.request(|client| {
            let volume = (volume * 200. - 100.) as i8;
            let id = client
                .set_volume(ClientScope::Current, volume)?
                .check_status(OK_VOLUME_SET)?
                .speak()?
                .check_status(OK_RECEIVING_DATA)?
                .send_lines(&data_lines(&text))?
                .receive_message_id()?
                .to_string();
            if let Some(ctl) = control.as_mut() {
                ctl.playing = true;
            }
            drop(control);
            let started = Instant::now();
            loop {
                if started.elapsed() >= self.completion_timeout {
                    return Err(ClientError::Io(super::completion_timeout_error()));
                }
                match client.receive_event() {
                    Ok(event) if event.id.message == id => match event.ntype {
                        EventType::End => break Ok(true),
                        EventType::Cancel => break Ok(false),
                        _ => (),
                    },
                    Ok(_) => (),
                    Err(ClientError::Io(err))
                        if matches!(err.kind(), ErrorKind::TimedOut | ErrorKind::WouldBlock) =>
                    {
                        if !self.control.lock().is_ok_and(|ctl| ctl.is_some()) {
                            break Ok(false);
                        }
                    }
                    Err(err) => break Err(err),
                }
            }
        });
        if let Some(ctl) = self.control.lock().map_err(Error::other)?.as_mut() {
            ctl.playing = false;
        }
        if !result? {
            return Err(Error::Canceled);
        }
        Ok(())
    }

    fn close(&self) -> Result<(), Error> {
        let control = self.control.lock().map_err(Error::other)?.take();
        let cancel = match control {
            // Numeric SSIP CANCEL targets a client ID, despite the crate's variant name.
            Some(Control {
                mut socket,
                uid,
                playing: true,
            }) => socket
                .cancel(MessageScope::Message(uid))
                .and_then(|c| c.check_status(OK_CANCELED))
                .map(|_| ()),
            _ => Ok(()),
        };
        self.client.lock().map_err(Error::other)?.take();
        Ok(cancel?)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{BufRead, BufReader, Write};
    use std::os::unix::net::UnixListener;
    use std::thread;

    type TestResult = Result<(), Box<dyn std::error::Error>>;

    fn dispatcher(
        script: &[(&str, &str)],
        test: impl FnOnce(Arc<dyn Speech>, std::sync::mpsc::Receiver<()>) -> TestResult,
    ) -> TestResult {
        let path = std::env::temp_dir().join(format!(
            "ssip-{}-{:?}",
            std::process::id(),
            thread::current().id()
        ));
        let listener = UnixListener::bind(&path)?;
        let (submitted, ready) = std::sync::mpsc::channel();
        thread::scope(|scope| {
            let server = scope.spawn(move || -> std::io::Result<()> {
                let (socket, _) = listener.accept()?;
                let (control, _) = listener.accept()?;
                control.set_read_timeout(Some(Duration::from_secs(5)))?;
                let mut control = BufReader::new(control);
                socket.set_read_timeout(Some(Duration::from_secs(5)))?;
                let mut reader = BufReader::new(socket);
                for &(command, reply) in [
                    ("SET self CLIENT_NAME mygospeak:mygospeak:main", "208 OK"),
                    ("SET self NOTIFICATION end on", "220 OK"),
                    ("SET self NOTIFICATION cancel on", "220 OK"),
                    ("HISTORY GET CLIENT_ID", "245-5\r\n245 OK"),
                ]
                .iter()
                .chain(script)
                {
                    let mut line = String::new();
                    if command.starts_with("CANCEL ") {
                        control.read_line(&mut line)?;
                        write!(control.get_mut(), "213 OK\r\n")?;
                    } else {
                        reader.read_line(&mut line)?;
                    }
                    assert_eq!(line, format!("{command}\r\n"));
                    if !reply.is_empty() {
                        write!(reader.get_mut(), "{reply}\r\n")?;
                    }
                    if command == "." {
                        let _ = submitted.send(());
                    }
                }
                assert_eq!(reader.read_line(&mut String::new())?, 0);
                assert_eq!(control.read_line(&mut String::new())?, 0);
                Ok(())
            });
            let client = connect(
                Builder::new()
                    .path(&path)
                    .timeout(Duration::from_millis(250)),
                Duration::from_millis(500),
            );
            std::fs::remove_file(path)?;
            let result = test(client?, ready);
            server.join().map_err(|_| "dispatcher panicked")??;
            result
        })
    }

    #[test]
    fn waits_for_the_matching_message_and_preserves_system_voice() -> TestResult {
        dispatcher(
            &[
                ("GET LANGUAGE", "251-en-GB\r\n251 OK"),
                ("SET self VOLUME 50", "218 OK"),
                ("SPEAK", "230 OK"),
                ("hello", ""),
                (
                    ".",
                    "225-13\r\n225 OK\r\n703-12\r\n703-5\r\n703 CANCELED\r\n702-13\r\n702-5\r\n702 END",
                ),
                ("GET LANGUAGE", "251-en-GB\r\n251 OK"),
                ("SET self LANGUAGE zh", "201 OK"),
                (
                    "LIST SYNTHESIS_VOICES",
                    "249-en\ten-US\tnone\r\n249-hk\tzh-HK\tnone\r\n249-cm\tcmn-Hans-CN\tnone\r\n249 OK",
                ),
                ("SET self SYNTHESIS_VOICE cm", "209 OK"),
            ],
            |voice, _| {
                voice.set_language("en".into())?;
                voice.speak("hello".into(), 0.75)?;
                voice.set_language("zh".into())?;
                voice.close()?;
                Ok(())
            },
        )
    }

    #[test]
    fn close_cancels_only_the_active_client_while_waiting_for_completion() -> TestResult {
        dispatcher(
            &[
                ("SET self VOLUME 100", "218 OK"),
                ("SPEAK", "230 OK"),
                ("hello", ""),
                (".", "225-13\r\n225 OK"),
                ("CANCEL 5", "703-13\r\n703-5\r\n703 CANCELED"),
            ],
            |voice, ready| {
                let playback = Arc::clone(&voice);
                let speaking = thread::spawn(move || playback.speak("hello".into(), 1.));
                ready.recv()?;
                voice.close()?;
                assert!(matches!(speaking.join(), Ok(Err(Error::Canceled))));
                Ok(())
            },
        )
    }

    #[test]
    fn timeout_and_bad_replies_discard_the_connection_without_cancel() -> TestResult {
        for reply in ["", "220 OK", "malformed"] {
            dispatcher(&[("GET LANGUAGE", reply)], |voice, _| {
                assert!(matches!(
                    voice.set_language("en".into()),
                    Err(Error::Other { .. })
                ));
                assert!(matches!(voice.speak("next".into(), 1.), Err(Error::Closed)));
                voice.close()?;
                Ok(())
            })?;
        }
        Ok(())
    }

    #[test]
    fn ignores_blank_text_and_mutes_invalid_volume() -> TestResult {
        dispatcher(
            &[
                ("SET self VOLUME -100", "218 OK"),
                ("SPEAK", "230 OK"),
                ("hello", ""),
                (".", "225-13\r\n225 OK\r\n702-13\r\n702-5\r\n702 END"),
            ],
            |voice, _| {
                voice.speak("  \n".into(), 1.)?;
                voice.speak("hello".into(), f64::NAN)?;
                voice.close()?;
                Ok(())
            },
        )
    }

    #[test]
    fn missing_terminal_event_expires_the_connection() -> TestResult {
        dispatcher(
            &[
                ("SET self VOLUME 100", "218 OK"),
                ("SPEAK", "230 OK"),
                ("hello", ""),
                (".", "225-13\r\n225 OK"),
            ],
            |voice, _| {
                assert!(
                    matches!(voice.speak("hello".into(), 1.), Err(Error::Other { message, .. }) if message.contains("timed out"))
                );
                assert!(matches!(voice.speak("next".into(), 1.), Err(Error::Closed)));
                voice.close()?;
                Ok(())
            },
        )
    }

    #[test]
    fn escapes_ssip_data_without_ending_the_message() {
        assert_eq!(
            data_lines("hello\r\n.\n..\n.你好\n\nend"),
            ["hello", "..", "...", "..你好", "", "end"]
        );
    }
}
