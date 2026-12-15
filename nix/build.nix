{
  lib,
  stdenv,
  targetPkgs,
  writeShellApplication,
  go,
  cargo,
  cmake,
  gnumake,
  coreutils,
  pkg-config,
  alsa-lib,
  zig,
  cargo-zigbuild,
  binutils,
  patchelf,
  gnutar,
  gzip,
  libx11,
  xorgproto,
  pipewire,
  nsis,
  zip,
}:
let
  inherit (targetPkgs.stdenv) hostPlatform cc;
  inherit (hostPlatform) isLinux isWindows isDarwin;
  inherit (hostPlatform.go) GOOS GOARCH;
  inherit (lib.importJSON ../mygo.json) slug version;
  target = "${GOOS}-${GOARCH}";
  artifact = "${slug}-${version}-${target}";
  media = targetPkgs.callPackage ./ffmpeg.nix { };
  interpreter =
    {
      amd64 = "/lib64/ld-linux-x86-64.so.2";
      arm64 = "/lib/ld-linux-aarch64.so.1";
    }
    .${GOARCH};
  winCargoTarget = hostPlatform.rust.cargoEnvVarTarget;
  winEnvTarget = lib.toLower winCargoTarget;
  winCC = "${cc.targetPrefix}${if cc.isClang then "clang" else "gcc"}";
  winCXX = "${cc.targetPrefix}${if cc.isClang then "clang++" else "g++"}";
  winAR = "${cc.bintools.targetPrefix}ar";
  winRustFlags =
    lib.optionalString (
      !cc.isClang
    ) "-L native=${targetPkgs.windows.pthreads}/lib -L native=${targetPkgs.windows.mcfgthreads}/lib "
    + "-C link-arg=-static";
in
writeShellApplication {
  name = "build-${target}";
  runtimeInputs = [
    go
    cargo
    cmake
    gnumake
    coreutils
    stdenv.cc
  ]
  ++ lib.optionals isLinux [
    pkg-config
    zig
    cargo-zigbuild
    binutils
    patchelf
    gnutar
    gzip
  ]
  ++ lib.optionals isWindows [
    cc
    cc.bintools
    nsis
    zip
  ];
  runtimeEnv = {
    CGO_ENABLED = "0";
    RUSTC = lib.getExe targetPkgs.buildPackages.rustc;
    LIVEENGINE_FFMPEG_DIR = "${media}";
  }
  // lib.optionalAttrs isLinux {
    MYGO_LDFLAGS = "-I ${interpreter}";
    # MyGo's native cache key does not include the selected FFmpeg and Opus builds.
    MYGO_NATIVE_CACHE = "off";
    NIX_DONT_SET_RPATH = "1";
    NIX_CFLAGS_COMPILE = "";
    NIX_LDFLAGS = "";
    PKG_CONFIG_PATH =
      lib.makeSearchPathOutput "dev" "lib/pkgconfig" [
        alsa-lib
        media.libopus
        libx11
        pipewire
      ]
      + ":${xorgproto}/share/pkgconfig";
  }
  // lib.optionalAttrs isWindows (
    {
      "CC_${winEnvTarget}" = winCC;
      "CXX_${winEnvTarget}" = winCXX;
      "AR_${winEnvTarget}" = winAR;
      "CARGO_TARGET_${winCargoTarget}_LINKER" = winCC;
      "CARGO_TARGET_${winCargoTarget}_RUSTFLAGS" = winRustFlags;
    }
    // lib.optionalAttrs (!cc.isClang) {
      "CFLAGS_${winEnvTarget}" = "-L${targetPkgs.windows.mcfgthreads}/lib";
      "CXXFLAGS_${winEnvTarget}" = "-L${targetPkgs.windows.mcfgthreads}/lib";
    }
  )
  // lib.optionalAttrs isDarwin {
    # capture-system-or-process-audio requires CATapDescription APIs from macOS 14.5+.
    # cc-wrapper reads DEVELOPER_DIR_<suffixSalt> directly when run outside a Nix build shell.
    "DEVELOPER_DIR_${cc.suffixSalt}" = "${targetPkgs.apple-sdk_15}";
    DEVELOPER_DIR = "${targetPkgs.apple-sdk_15}";
    SDKROOT = targetPkgs.apple-sdk_15.sdkroot;
  };
  text =
    lib.optionalString isLinux ''
      export ZIG_GLOBAL_CACHE_DIR="''${XDG_CACHE_HOME:-$HOME/.cache}/mygospeak/zig"
      export RUSTFLAGS="-C link-arg=-Wl,-rpath,\$ORIGIN/ffmpeg"
    ''
    + ''
      res="$PWD/resources/${target}"
      mkdir -p "$res"
      copied=()
      trap 'rm -rf -- "''${copied[@]}"' EXIT
      for file in "$LIVEENGINE_FFMPEG_DIR"/share/mygospeak/*; do
        dst="$res/''${file##*/}"
        [[ ! -e "$dst" && ! -L "$dst" ]] || { echo "Resource already exists: $dst" >&2; exit 1; }
        copied+=("$dst")
        cp -RL --no-preserve=mode "$file" "$dst"
      done

      cli_version=$(go list -m -f '{{.Version}}' github.com/egoist/mygo)
      go run "github.com/egoist/mygo/cmd/mygo@$cli_version" build -platform ${GOOS}/${GOARCH}
    ''
    + lib.optionalString isLinux ''
      if [[ -z "''${CI:-}" ]]; then
        bash ${./check-linux.sh} ${lib.escapeShellArg "build/${target}/${artifact}.tar.gz"} ${interpreter}
      fi
    ''
    + lib.optionalString isWindows ''
      cd build/${target}
      mapfile -t files < .mygo-files
      zip -qr -FS ${lib.escapeShellArg "../${artifact}.zip"} .mygo-files "''${files[@]}"
    '';
}
