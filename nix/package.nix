{
  lib,
  stdenv,
  runCommand,
  makeWrapper,
  patchelf,
  pkgs,
  dist,
}:
let
  inherit (lib.importJSON ../mygo.json) slug version;
  schemaDirs = lib.concatMapStringsSep ":" pkgs.glib.getSchemaDataDirPath [
    pkgs.gtk4
    pkgs.gsettings-desktop-schemas
  ];
  runtimeLibs = with pkgs; [
    alsa-lib
    cairo
    fontconfig
    gdk-pixbuf
    glib
    gtk4
    harfbuzz
    libdrm
    libepoxy
    libglvnd
    libpulseaudio
    libsecret
    libva
    libx11
    libxrandr
    pango
    pipewire
    vulkan-loader
  ];
in
runCommand "${slug}-${version}"
  {
    nativeBuildInputs = [
      makeWrapper
      patchelf
    ];
    passthru = { inherit runtimeLibs; };
    meta = {
      mainProgram = slug;
      description = "TeamSpeak desktop client";
      license = lib.licenses.gpl3Only;
    };
  }
  ''
    tar -xzf ${dist}/*.tar.gz
    dest="$out/libexec/${slug}"
    mkdir -p "$dest"
    install -m755 ${slug} "$dest/"
    cp -R lib*.so ffmpeg "$dest/"
    patchelf --set-interpreter ${stdenv.cc.bintools.dynamicLinker} "$dest/${slug}"
    makeWrapper "$dest/${slug}" "$out/bin/${slug}" \
      --prefix LD_LIBRARY_PATH : "$dest/ffmpeg:${lib.makeLibraryPath runtimeLibs}" \
      --prefix XDG_DATA_DIRS : "${schemaDirs}"
    install -Dm644 ${slug}.desktop "$out/share/applications/${slug}.desktop"
  ''
