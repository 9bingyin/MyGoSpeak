{
  stdenv,
  buildPackages,
  openh264,
  dav1d,
  nv-codec-headers-12,
}:
stdenv.mkDerivation {
  pname = "ffmpeg-live-windows";
  inherit (buildPackages.ffmpeg) version src;

  depsBuildBuild = [ buildPackages.stdenv.cc ];
  nativeBuildInputs = [
    buildPackages.nasm
    buildPackages.pkg-config
    buildPackages.perl
  ];
  buildInputs = [
    openh264
    dav1d
    nv-codec-headers-12
    buildPackages.amf-headers
  ];

  env.NIX_CFLAGS_COMPILE = "-I${buildPackages.amf-headers}/include";

  configureFlags = [
    "--arch=x86_64"
    "--target-os=mingw32"
    "--cross-prefix=${stdenv.cc.targetPrefix}"
    "--host-cc=${buildPackages.stdenv.cc}/bin/cc"
    "--pkg-config=${stdenv.cc.targetPrefix}pkg-config"
    "--enable-cross-compile"
    "--disable-static"
    "--enable-shared"
    "--disable-debug"
    "--disable-everything"
    "--disable-programs"
    "--disable-doc"
    "--disable-avdevice"
    "--disable-avformat"
    "--disable-avfilter"
    "--disable-swresample"
    "--disable-network"
    "--enable-avcodec"
    "--enable-avutil"
    "--enable-swscale"
    "--enable-d3d11va"
    "--enable-dxva2"
    "--enable-mediafoundation"
    "--enable-nvenc"
    "--enable-amf"
    "--enable-libopenh264"
    "--enable-libdav1d"
    "--enable-decoder=h264,hevc,av1,libdav1d,libopenh264,mjpeg"
    "--enable-encoder=h264_nvenc,hevc_nvenc,av1_nvenc,h264_amf,hevc_amf,av1_amf,h264_mf,hevc_mf,libopenh264"
    "--enable-hwaccel=h264_d3d11va,h264_d3d11va2,hevc_d3d11va,hevc_d3d11va2,av1_d3d11va,av1_d3d11va2,h264_dxva2,hevc_dxva2"
    "--enable-parser=h264,hevc,av1"
    "--enable-bsf=h264_mp4toannexb,hevc_mp4toannexb,dump_extradata"
  ];

  postConfigure = ''
    for bsf in dump_extradata h264_mp4toannexb hevc_mp4toannexb; do
      grep -q "ff_''${bsf}_bsf" libavcodec/bsf_list.c || exit 1
    done
  '';

  configurePlatforms = [ ];
  enableParallelBuilding = true;
}
