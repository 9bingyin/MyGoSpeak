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
  cargoTarget = hostPlatform.rust.cargoEnvVarTarget;
  winEnvTarget = lib.toLower cargoTarget;
  winCC = "${cc.targetPrefix}${if cc.isClang then "clang" else "gcc"}";
  winCXX = "${cc.targetPrefix}${if cc.isClang then "clang++" else "g++"}";
  winAR = "${cc.bintools.targetPrefix}ar";
  winThreadFlag = "-L${targetPkgs.windows.mcfgthreads}/lib";
  winRustFlags =
    lib.optionalString (
      !cc.isClang
    ) "-L native=${targetPkgs.windows.pthreads}/lib -L native=${targetPkgs.windows.mcfgthreads}/lib "
    + "-C link-arg=-static";

  runtimeInputs = [
    go
    cargo
    targetPkgs.buildPackages.rustc
    cmake
    gnumake
    coreutils
  ]
  ++ lib.optional (!isDarwin) stdenv.cc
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
    NIX_DONT_SET_RPATH = "1";
    NIX_CFLAGS_COMPILE = "";
    NIX_LDFLAGS = "";
    PKG_CONFIG_PATH =
      lib.makeSearchPathOutput "dev" "lib/pkgconfig" [
        alsa-lib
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
      "CARGO_TARGET_${cargoTarget}_LINKER" = winCC;
      "CARGO_TARGET_${cargoTarget}_RUSTFLAGS" = winRustFlags;
      "CFLAGS_${winEnvTarget}" = lib.concatStringsSep " " (
        # libopus still builds NEON sources without runtime detection, but omits their declarations.
        lib.optionals hostPlatform.isAarch64 [
          "-DOPUS_ARM_MAY_HAVE_NEON"
          "-DOPUS_ARM_MAY_HAVE_NEON_INTR"
        ]
        ++ lib.optional (!cc.isClang) winThreadFlag
      );
    }
    // lib.optionalAttrs (!cc.isClang) {
      "CXXFLAGS_${winEnvTarget}" = winThreadFlag;
    }
  )
  // lib.optionalAttrs isDarwin {
    # Use macOS's system toolchain and SDK so shipped binaries link /usr/lib/libiconv
    # instead of Nix's store libraries or stripped apple-sdk stubs.
    CC = "/usr/bin/clang";
    CXX = "/usr/bin/clang++";
    "CARGO_TARGET_${cargoTarget}_LINKER" = "/usr/bin/clang";
  };

  # MyGo does not key its native cache on FFmpeg or target-specific compiler flags.
  nativeKey = builtins.hashString "sha256" (
    builtins.toJSON {
      inherit runtimeEnv;
      tools = lib.makeBinPath runtimeInputs;
    }
  );
in
writeShellApplication {
  name = "build-${target}";
  inherit runtimeInputs runtimeEnv;
  text =
    lib.optionalString isLinux ''
      export ZIG_GLOBAL_CACHE_DIR="''${XDG_CACHE_HOME:-$HOME/.cache}/mygospeak/zig"
      export RUSTFLAGS="-C link-arg=-Wl,-rpath,\$ORIGIN/ffmpeg"
    ''
    + lib.optionalString isDarwin ''
      unset DEVELOPER_DIR SDKROOT
      SDKROOT=$(/usr/bin/xcrun --show-sdk-path)
      export SDKROOT
      sdkKey=$({ /usr/bin/xcrun --show-sdk-build-version; /usr/bin/clang --version; } | sha256sum)
    ''
    + ''
      cache="''${MYGO_NATIVE_CACHE:-''${XDG_CACHE_HOME:-$HOME/.cache}/mygospeak/native}"
      if [[ "$cache" == /* ]]; then
        export MYGO_NATIVE_CACHE="$cache/${nativeKey}${lib.optionalString isDarwin "-\${sdkKey%% *}"}"
        # MyGo's local installation stamps omit the cache directory. Reinstall on a hit.
        rm -f .mygo/native/${target}/.mygo-*.key
      fi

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
