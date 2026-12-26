# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.0-alpha.12](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.12) - 2026-12-27

### Added

- Click the server name to view live statistics, server details and recent events. Right-click it to open the server menu.
- Server announcements and welcome messages support Markdown and TeamSpeak BBCode. The overview also shows the server banner.

### Changed

- Click an empty area to clear your selection in the channel tree or stream source picker.

### Fixed

- Fixed member highlighting on hover and Shift selection after clearing a selection.
- The microphone test now fades out with the rest of the settings panel.
- Fixed cases where a stream could capture the wrong source or the preview could block clicks.
- Improved recovery when a shared window pauses or a stream loses audio or video.

## [0.1.0-alpha.11](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.11) - 2026-12-24

### Added

- Share your camera on macOS or choose among multiple cameras on Windows.
- Switch sources, adjust video quality or change which apps share audio without stopping your stream.
- See who's watching in the stream header. Enable Stream statistics under Diagnostics → Network & streams to check each viewer's connection quality and the link to the server.

### Changed

- Click anywhere on a settings row to toggle its switch.
- If you're connected to a server, confirm the restart directly on the Updates page instead of in a separate dialog.

### Fixed

- Fixed an issue that could make HEVC and AV1 appear unavailable on AMD GPUs.
- Fixed redundant frame updates and delayed release of video resources on Windows.
- The stream view now follows the app theme.

## [0.1.0-alpha.10](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.10) - 2026-12-22

### Added

- In Storage & Network, see how much disk space avatars, chat images, cloud profiles and logs use. Clear individual categories or all caches at once.
- Choose a direct connection, use the system proxy or configure a proxy manually. Test the connection before applying your settings.
- In Diagnostics, track memory usage over time, clear in-memory caches and set a soft memory limit for the Go runtime.

### Changed

- Settings pages now use the same margins and card padding, so controls stay aligned as you switch tabs.

## [0.1.0-alpha.9](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.9) - 2026-12-21

### Added

- Choose voice activation, push-to-talk or continuous transmission in Audio Settings. Set a push-to-talk shortcut and adjust the release delay from 0 to 1 second. After 2 minutes, release the shortcut and press it again to keep talking.
- Use push-to-talk while another app has focus. On Wayland, your desktop must support the Global Shortcuts portal.
- Watch VP8 and VP9 streams with hardware or software decoding. Streaming still uses H.264, H.265 or AV1.

### Changed

- MyGoSpeak now tests hardware encoders and decoders in separate processes before listing them in Settings. If a driver hangs or crashes during a test, other codecs remain available.
- The AFK icon stays still when you hover over it or click it.

## [0.1.0-alpha.8](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.8) - 2026-12-20

### Added

- Format channel messages as you type with a native rich text toolbar. Add links, headings, lists, quotes, code blocks and tables, or preview the message before sending.
- Read TeamSpeak 6 Markdown and common BBCode in chat. Click to reveal spoilers or expand collapsed sections.

### Changed

- Press Enter to send or Shift+Enter for a new line. If sending fails, the draft keeps its formatting without overwriting newer edits.
- The image picker now uses a picture icon instead of a paperclip.

## [0.1.0-alpha.7](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.7) - 2026-12-19

### Added

- Select multiple members with Ctrl (Command on macOS) or Shift and drag them to another channel. The preview shows the selected members. Press Escape to cancel.
- Customize sounds and spoken announcements for channel activity, messages, streams, recording and permission changes.
- Enable a local reminder when you speak while muted. It stays off by default and never transmits your voice.
- Reply to pokes and watch streams directly from notifications. Optional desktop notifications omit poke messages.

### Changed

- Notifications now appear in the top-right corner, away from the chat input. Update progress stays in the bottom-right corner.
- Notification sounds and previews follow your voice output device, with a separate volume control.

### Fixed

- Canceling an operation no longer hides unrelated cleanup errors.
- Sound playback errors now distinguish device failures from timeouts. Hover over a failed update in Settings to see the cause.

## [0.1.0-alpha.6](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.6) - 2026-12-19

### Added

- A compact notification in the bottom-right corner shows download progress and lets you download, retry or restart. Dismissing it keeps the download running.
- MyGoSpeak now has a blue guitar pick and compass as its app icon.

### Changed

- Check for updates, read release notes and install new versions in Settings → Updates without opening a separate window.
- MyGoSpeak asks for confirmation before restarting while connected to a voice server.
- Audio device selection and settings navigation now use native MyGo controls.

### Fixed

- The Updates page no longer reports that you're up to date based only on the time of a previous check.

## [0.1.0-alpha.5](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.5) - 2026-12-17

### Added

- Find codec licenses, source code and patches under Settings → About → Open-Source Licenses.
- Run MyGoSpeak on Linux with `nix run`. Use `nix build .#dist` to build packages for the Linux host and both Windows architectures.

### Changed

- Windows now uses x264 instead of OpenH264 for H.264 software encoding. The OpenH264 toggle has been removed.
- Windows and Linux ship fewer shared libraries by bundling codecs into FFmpeg. Linux retains software encoding for H.264, H.265 and AV1.
- Nix builds can reuse the native audio and video engines from the MyGoSpeak Cachix cache.

### Fixed

- Flush the SVT-AV1 encoder when a stream stops or changes resolution so it shuts down cleanly even with queued frames.

## [0.1.0-alpha.4](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.4) - 2026-12-17

### Fixed

- Keep the selected interface language after restarting the app, including when switching back to the system language.

## [0.1.0-alpha.3](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.3) - 2026-12-16

### Added

- Read the DeepFilterNet, Opus and FFmpeg licenses offline under Settings → About → Open-Source Licenses. The installer no longer places separate license files next to the app.

### Changed

- Raise quiet voices faster and remember each speaker's original loudness instead of the applied gain. The client relearns automatic levels after the upgrade and keeps manual volume settings.
- Share one Cargo workspace across the Rust modules and keep native build caches separate for each build environment.

### Fixed

- Keep member volume and mute settings tied to the correct connection when reconnecting or switching servers.
- Handle unaligned pixel data when capturing HDR screens on Windows.

## [0.1.0-alpha.2](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.2) - 2026-12-16

### Changed

- Bundle libopus in the voice and streaming engines. Voice encoding now adjusts forward error correction based on uplink packet loss reported by the server.
- Use system speech synthesis for notifications on Linux, Windows and macOS. Limit queued notifications and interrupt playback when previewing a voice.
- Switch notification sounds to 16-bit ALAC and normalize their loudness to −23 LUFS.

## [0.1.0-alpha.1](https://github.com/9bingyin/MyGoSpeak/releases/tag/v0.1.0-alpha.1) - 2026-12-16

### Added

- Initial alpha release.
