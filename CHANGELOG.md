# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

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
