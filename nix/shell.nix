{
  lib,
  stdenv,
  apple-sdk_15 ? null,
  mkShell,
  pkg-config,
  bun,
  cargo,
  clippy,
  cmake,
  delve,
  go,
  golangci-lint,
  gopls,
  rust-analyzer,
  rustc,
  rustfmt,
  alsa-lib,
  cairo,
  ffmpeg,
  fontconfig,
  gdk-pixbuf,
  glib,
  gtk4,
  harfbuzz,
  libepoxy,
  libglvnd,
  libopus,
  libpulseaudio,
  libsecret,
  libva,
  libx11,
  pango,
  pipewire,
  vulkan-loader,
}:
let
  inherit (stdenv.hostPlatform) isLinux isDarwin;
in
mkShell {
  env.CGO_ENABLED = "0";

  buildInputs =
    lib.optionals isLinux [
      alsa-lib
      ffmpeg.dev
      libopus
      libva
      libx11
      pipewire.dev
    ]
    ++ lib.optional isDarwin apple-sdk_15;

  packages = [
    bun
    cargo
    clippy
    delve
    go
    golangci-lint
    gopls
    rust-analyzer
    rustc
    rustfmt
  ]
  ++ lib.optional isLinux pkg-config
  ++ lib.optional isDarwin cmake;

  shellHook = lib.optionalString isLinux ''
    export LD_LIBRARY_PATH="${
      lib.makeLibraryPath [
        alsa-lib
        cairo
        ffmpeg
        fontconfig
        gdk-pixbuf
        glib
        gtk4
        harfbuzz
        libepoxy
        libglvnd
        libopus
        libpulseaudio
        libsecret
        libva
        libx11
        pango
        pipewire
        vulkan-loader
      ]
    }''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
  '';
}
