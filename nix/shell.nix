{
  lib,
  stdenv,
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
mkShell {
  env.CGO_ENABLED = "0";

  nativeBuildInputs = lib.optionals stdenv.hostPlatform.isLinux [
    pkg-config
  ];

  buildInputs = lib.optionals stdenv.hostPlatform.isLinux [
    alsa-lib
    ffmpeg.dev
    libopus
    libva
    libx11
    pipewire.dev
  ];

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
  ++ lib.optional stdenv.hostPlatform.isDarwin cmake;

  shellHook = lib.optionalString stdenv.hostPlatform.isLinux ''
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
