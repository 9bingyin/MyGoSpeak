{
  lib,
  pkgs,
  stdenvNoCC,
  rustPlatform,
  targetPkgs,
  media,
  mygo,
}:
let
  inherit (targetPkgs.stdenv) hostPlatform cc;
  inherit (hostPlatform) isLinux isWindows;
  inherit (hostPlatform.go) GOOS GOARCH;
  target = "${GOOS}-${GOARCH}";
  cargoTarget = hostPlatform.rust.cargoEnvVarTarget;
in
stdenvNoCC.mkDerivation {
  name = "mygospeak-engines-${target}";
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../Cargo.toml
      ../Cargo.lock
      ../internal/audioengine
      ../internal/liveengine
      ../internal/rust
    ];
  };

  cargoDeps = rustPlatform.importCargoLock { lockFile = ../Cargo.lock; };
  nativeBuildInputs =
    with pkgs;
    [
      mygo
      cargo
      targetPkgs.buildPackages.rustc
      rustPlatform.cargoSetupHook
      cmake
      gnumake
      pkgs.stdenv.cc
    ]
    ++ lib.optionals isLinux [
      pkg-config
      zig
      cargo-zigbuild
      binutils
    ]
    ++ lib.optionals isWindows [
      cc
      cc.bintools
    ];
  env = {
    MYGO_NATIVE_CACHE = "off";
    CARGO_NET_OFFLINE = "true";
    RUSTC = lib.getExe targetPkgs.buildPackages.rustc;
    LIVEENGINE_FFMPEG_DIR = "${media}";
  }
  // lib.optionalAttrs isLinux {
    RUSTFLAGS = "-C link-arg=-Wl,-rpath,$ORIGIN/ffmpeg";
    NIX_DONT_SET_RPATH = "1";
    NIX_CFLAGS_COMPILE = "";
    NIX_LDFLAGS = "";
    PKG_CONFIG_PATH =
      lib.makeSearchPathOutput "dev" "lib/pkgconfig" [
        pkgs.alsa-lib
        pkgs.libx11
        pkgs.libxrandr
        pkgs.libxrender
        pkgs.pipewire
      ]
      + ":${pkgs.xorgproto}/share/pkgconfig";
  }
  // lib.optionalAttrs isWindows (
    let
      envTarget = lib.toLower cargoTarget;
      ccName = "${cc.targetPrefix}${if cc.isClang then "clang" else "gcc"}";
      threadFlag = "-L${targetPkgs.windows.mcfgthreads}/lib";
    in
    {
      "CC_${envTarget}" = ccName;
      "CXX_${envTarget}" = "${cc.targetPrefix}${if cc.isClang then "clang++" else "g++"}";
      "AR_${envTarget}" = "${cc.bintools.targetPrefix}ar";
      "CARGO_TARGET_${cargoTarget}_LINKER" = ccName;
      "CARGO_TARGET_${cargoTarget}_RUSTFLAGS" = lib.concatStringsSep " " (
        lib.optionals (!cc.isClang) [
          "-L native=${targetPkgs.windows.pthreads}/lib"
          "-L native=${targetPkgs.windows.mcfgthreads}/lib"
        ]
        ++ [ "-C link-arg=-static" ]
      );
      "CFLAGS_${envTarget}" = lib.concatStringsSep " " (
        # libopus still builds NEON sources without runtime detection, but omits their declarations.
        lib.optionals hostPlatform.isAarch64 [
          "-DOPUS_ARM_MAY_HAVE_NEON"
          "-DOPUS_ARM_MAY_HAVE_NEON_INTR"
        ]
        ++ lib.optional (!cc.isClang) threadFlag
      );
    }
    // lib.optionalAttrs (!cc.isClang) {
      "CXXFLAGS_${envTarget}" = threadFlag;
    }
  );

  dontConfigure = true;
  dontFixup = true;
  buildPhase = ''
    export HOME="$TMPDIR"
    export CARGO_BUILD_JOBS="$NIX_BUILD_CORES"
    for module in audioengine liveengine; do
      dir=internal/$module
      mygo native build -target ${target} "$dir"
      cmp "$dir/''${module}_native.go" "$src/$dir/''${module}_native.go"
      cmp "$dir/rust/src/mygo.rs" "$src/$dir/rust/src/mygo.rs"
    done
  '';
  installPhase = ''
    mkdir -p "$out"
    install -m755 .mygo/native/${target}/*.${if isWindows then "dll" else "so"} "$out/"
  '';
}
