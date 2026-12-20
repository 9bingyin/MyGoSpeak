{
  lib,
  stdenv,
  ffmpeg-headless,
  buildPackages,
  symlinkJoin,
  callPackage,
  patchelf,
  x264,
  dav1d,
  llvmPackages,
  windows ? null,
}:
let
  inherit (stdenv.hostPlatform) isLinux isWindows isDarwin;
  linux = callPackage ./linux-compat.nix { };
  withGPLCodecs = isLinux || isWindows;
  codecs = if isLinux then linux else { inherit x264 dav1d; };
  licenseFile = if withGPLCodecs then "COPYING.GPLv3" else "COPYING.LGPLv2.1";
  sources = builtins.readFile ../internal/desktop/licenses/SOURCES;
  revisions = [
    ffmpeg-headless.src.rev
    x264.src.rev
    dav1d.src.rev
    (lib.importJSON ../flake.lock).nodes.nixpkgs.locked.rev
  ]
  ++ lib.optionals isLinux [
    linux.x265.src.tag
    linux.svt-av1.src.rev
  ];

  ffmpeg = ffmpeg-headless.override (
    lib.optionalAttrs isLinux {
      inherit (linux)
        stdenv
        x265
        svt-av1
        libva-minimal
        ;
    }
    // lib.optionalAttrs withGPLCodecs {
      # Liveengine only sends 8-bit I420 or NV12 to the encoder.
      x264 = (codecs.x264.override { enableShared = false; }).overrideAttrs (prev: {
        configureFlags = prev.configureFlags ++ [
          "--disable-cli"
          "--enable-static"
          "--bit-depth=8"
          "--chroma-format=420"
        ];
        makeFlags = [ "install-lib-static" ];
      });
    }
    // {
      dav1d = codecs.dav1d.overrideAttrs (prev: {
        mesonFlags = prev.mesonFlags ++ [
          "-Ddefault_library=static"
          "-Db_staticpic=true"
          "-Denable_tests=false"
        ];
      });
      withHeadlessDeps = false;
      withGPL = withGPLCodecs;
      withVersion3 = withGPLCodecs;
      buildAvcodec = true;
      buildAvutil = true;
      buildSwscale = true;
      withX264 = withGPLCodecs;
      withDav1d = true;
      withNvcodec = isLinux || isWindows;
      withNvenc = isLinux || isWindows;
      withVaapi = isLinux;
      withDrm = isLinux;
      withX265 = isLinux;
      withSvtav1 = isLinux;
      withAmf = isWindows;
      amf-headers = buildPackages.amf-headers;
    }
  );

  libs = ffmpeg.overrideAttrs (prev: {
    # The default MinGW64 package is marked broken with its full DLL dependency set.
    meta = prev.meta // lib.optionalAttrs isWindows { broken = false; };
    doCheck = false;
    nativeBuildInputs = prev.nativeBuildInputs ++ lib.optional isLinux buildPackages.binutils-unwrapped;
    configureFlags =
      prev.configureFlags
      ++ [
        "--disable-everything"
        "--enable-decoder=h264,hevc,av1,libdav1d,vp8,vp9,mjpeg"
        "--enable-parser=h264,hevc,av1"
        "--enable-bsf=h264_mp4toannexb,hevc_mp4toannexb,dump_extradata"
      ]
      ++ lib.optionals isLinux [
        "--cc=clang"
        "--cxx=clang++"
        # Static x265 needs Zig's C++ runtime when linked by the C driver.
        "--extra-libs=-lc++ -lm -lpthread"
        # Only build-time executables link the sandbox's newer libdrm/libva against Zig's libc stubs.
        "--extra-ldexeflags=-Wl,--allow-shlib-undefined"
        "--enable-encoder=libx264,libx265,libsvtav1,h264_vaapi,hevc_vaapi,av1_vaapi,h264_nvenc,hevc_nvenc,av1_nvenc"
        "--enable-hwaccel=h264_vaapi,hevc_vaapi,av1_vaapi,vp8_vaapi,vp9_vaapi"
      ]
      ++ lib.optionals isWindows [
        "--enable-d3d11va"
        "--enable-dxva2"
        "--enable-mediafoundation"
        "--enable-encoder=h264_nvenc,hevc_nvenc,av1_nvenc,h264_amf,hevc_amf,av1_amf,h264_mf,hevc_mf,libx264"
        "--enable-hwaccel=h264_d3d11va,h264_d3d11va2,hevc_d3d11va,hevc_d3d11va2,av1_d3d11va,av1_d3d11va2,h264_dxva2,hevc_dxva2,vp9_d3d11va,vp9_d3d11va2,vp9_dxva2"
      ]
      ++ lib.optional (isWindows && !stdenv.cc.isClang) "--extra-ldflags=-static-libgcc"
      ++ lib.optionals (isWindows && stdenv.cc.isClang) [
        "--windres=${stdenv.cc.bintools}/bin/${stdenv.cc.targetPrefix}windres -I${windows.mingw_w64_headers}/include"
      ]
      ++ lib.optionals isDarwin [
        "--install-name-dir=@loader_path"
        "--disable-autodetect"
        "--enable-videotoolbox"
        "--enable-encoder=h264_videotoolbox,hevc_videotoolbox"
        "--enable-hwaccel=h264_videotoolbox,hevc_videotoolbox,av1_videotoolbox,vp9_videotoolbox"
      ];
    env =
      (prev.env or { })
      // lib.optionalAttrs isWindows {
        NIX_CFLAGS_COMPILE = "${prev.env.NIX_CFLAGS_COMPILE or ""} -I${buildPackages.amf-headers}/include";
      };
    # Zig's glibc stubs expose the obsolete sysctl symbol without the header.
    postPatch =
      (prev.postPatch or "")
      # VideoToolbox may silently decode HEVC in software. Leave software
      # fallback to the normal FFmpeg decoder rather than advertising it as VT.
      + lib.optionalString isDarwin ''
        substituteInPlace libavcodec/videotoolbox.c \
          --replace-fail 'avctx->codec_id == AV_CODEC_ID_HEVC
                                || avctx->codec_id == AV_CODEC_ID_PRORES' 'avctx->codec_id == AV_CODEC_ID_PRORES'
      ''
      + lib.optionalString isLinux ''
        substituteInPlace configure --replace-fail 'check_func  sysctl' 'check_func_headers sys/sysctl.h sysctl'
      '';
    postConfigure =
      prev.postConfigure
      + "\n"
      + ''
        for bsf in dump_extradata h264_mp4toannexb hevc_mp4toannexb; do
          grep -q "ff_''${bsf}_bsf" libavcodec/bsf_list.c || exit 1
        done
      '';
  });
in
assert lib.assertMsg (lib.all (rev: lib.hasInfix "/${rev}" sources)
  revisions
) "Update internal/desktop/licenses/SOURCES to match the pinned media sources and patches";
symlinkJoin {
  name = "ffmpeg-live-${libs.version}";
  paths = [
    libs.lib
    libs.dev
    libs.out
  ];
  nativeBuildInputs = lib.optional isLinux patchelf ++ lib.optional isDarwin buildPackages.cctools;
  dontFixup = true;
  postBuild = ''
    # About embeds the licenses from the bundled sources.
    cmp ${libs.src}/${licenseFile} ${../internal/desktop/licenses + "/${licenseFile}"}
    cmp ${codecs.dav1d.src}/COPYING ${../internal/desktop/licenses/dav1d-LICENSE.txt}
    dest="$out/share/mygospeak"
    mkdir -p "$dest"
  ''
  + lib.optionalString isWindows ''
    install -m755 "$out"/bin/{avcodec,avutil,swscale}-*.dll "$dest/"
    ${lib.optionalString stdenv.hostPlatform.isAarch64 ''
      # Both Rust engines import libunwind independently of FFmpeg.
      install -m755 ${llvmPackages.libunwind}/bin/libunwind.dll "$dest/"
    ''}
    ${stdenv.cc.bintools}/bin/${stdenv.cc.targetPrefix}strip --strip-unneeded "$dest"/*.dll
  ''
  + lib.optionalString isDarwin ''
    for file in "$out"/lib/lib{avcodec,avutil,swscale}.dylib; do
      name=$(otool -D "$file" | tail -n 1)
      [[ "$name" == @loader_path/* ]]
      install -m755 "$file" "$dest/''${name##*/}"
    done
  ''
  + lib.optionalString isLinux ''
    # Leave the desktop and GPU driver stack to the host.
    for file in ${libs.lib}/lib/{libavcodec,libavutil,libswscale}.so; do
      install -Dm755 "$file" "$dest/ffmpeg/$(patchelf --print-soname "$file")"
    done
    patchelf --set-rpath '$ORIGIN' "$dest"/ffmpeg/*
  '';
}
