{
  lib,
  stdenv,
  ffmpeg-headless,
  buildPackages,
  symlinkJoin,
  callPackage,
  patchelf,
  windows ? null,
}:
let
  inherit (stdenv.hostPlatform) isLinux isWindows isDarwin;
  linux = callPackage ./linux-compat.nix { };
  licenseFile = if isLinux then "COPYING.GPLv3" else "COPYING.LGPLv2.1";
  libs =
    (ffmpeg-headless.override (
      lib.optionalAttrs isLinux {
        inherit (linux)
          stdenv
          x264
          x265
          svt-av1
          dav1d
          libva-minimal
          ;
      }
      // {
        withHeadlessDeps = false;
        withGPL = isLinux;
        withVersion3 = isLinux;
        buildAvcodec = true;
        buildAvutil = true;
        buildSwscale = true;
        withDav1d = isLinux || isWindows;
        withOpenh264 = isWindows;
        withNvcodec = isLinux || isWindows;
        withNvenc = isLinux || isWindows;
        withVaapi = isLinux;
        withDrm = isLinux;
        withX264 = isLinux;
        withX265 = isLinux;
        withSvtav1 = isLinux;
        withAmf = isWindows;
        amf-headers = buildPackages.amf-headers;
      }
    )).overrideAttrs
      (prev: {
        # The default MinGW64 package is marked broken with its full DLL dependency set.
        meta = prev.meta // lib.optionalAttrs isWindows { broken = false; };
        doCheck = false;
        nativeBuildInputs = prev.nativeBuildInputs ++ lib.optional isLinux buildPackages.binutils-unwrapped;
        configureFlags =
          prev.configureFlags
          ++ [
            "--disable-everything"
            "--enable-decoder=h264,hevc,av1,mjpeg"
            "--enable-parser=h264,hevc,av1"
            "--enable-bsf=h264_mp4toannexb,hevc_mp4toannexb,dump_extradata"
          ]
          ++ lib.optionals isLinux [
            "--cc=clang"
            "--cxx=clang++"
            # Only build-time executables link the sandbox's newer libdrm/libva against Zig's libc stubs.
            "--extra-ldexeflags=-Wl,--allow-shlib-undefined"
            "--enable-decoder=libdav1d"
            "--enable-encoder=libx264,libx265,libsvtav1,h264_vaapi,hevc_vaapi,av1_vaapi,h264_nvenc,hevc_nvenc,av1_nvenc"
            "--enable-hwaccel=h264_vaapi,hevc_vaapi,av1_vaapi"
          ]
          ++ lib.optionals isWindows [
            "--enable-d3d11va"
            "--enable-dxva2"
            "--enable-mediafoundation"
            "--enable-decoder=libdav1d,libopenh264"
            "--enable-encoder=h264_nvenc,hevc_nvenc,av1_nvenc,h264_amf,hevc_amf,av1_amf,h264_mf,hevc_mf,libopenh264"
            "--enable-hwaccel=h264_d3d11va,h264_d3d11va2,hevc_d3d11va,hevc_d3d11va2,av1_d3d11va,av1_d3d11va2,h264_dxva2,hevc_dxva2"
          ]
          ++ lib.optionals (isWindows && stdenv.cc.isClang) [
            "--windres=${stdenv.cc.bintools}/bin/${stdenv.cc.targetPrefix}windres -I${windows.mingw_w64_headers}/include"
          ]
          ++ lib.optionals isDarwin [
            "--install-name-dir=@loader_path"
            "--disable-autodetect"
            "--enable-videotoolbox"
            "--enable-encoder=h264_videotoolbox,hevc_videotoolbox"
            "--enable-hwaccel=h264_videotoolbox,hevc_videotoolbox,av1_videotoolbox"
          ];
        env =
          (prev.env or { })
          // lib.optionalAttrs isWindows {
            NIX_CFLAGS_COMPILE = "${prev.env.NIX_CFLAGS_COMPILE or ""} -I${buildPackages.amf-headers}/include";
          };
        # Zig's glibc stubs expose the obsolete sysctl symbol without the header.
        postPatch =
          (prev.postPatch or "")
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
    # The client displays the bundled FFmpeg license in About.
    cmp ${libs.src}/${licenseFile} ${../internal/desktop/licenses + "/${licenseFile}"}
    dest="$out/share/mygospeak"
    mkdir -p "$dest"
  ''
  + lib.optionalString isWindows ''
    install -m755 "$out"/bin/*.dll "$dest/"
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
    for file in ${libs.lib}/lib/{libavcodec,libavutil,libswscale}.so \
      ${linux.x264.lib}/lib/libx264.so ${linux.x265}/lib/libx265.so \
      ${linux.dav1d}/lib/libdav1d.so ${linux.svt-av1}/lib/libSvtAv1Enc.so; do
      install -Dm755 "$file" "$dest/ffmpeg/$(patchelf --print-soname "$file")"
    done
    patchelf --set-rpath '$ORIGIN' "$dest"/ffmpeg/*
  '';
}
