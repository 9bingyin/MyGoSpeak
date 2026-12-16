{
  lib,
  pkgs,
  targetPkgs,
  mygo,
}:
let
  inherit (targetPkgs.stdenv.hostPlatform) isLinux isWindows isDarwin;
  inherit (targetPkgs.stdenv.hostPlatform.go) GOOS GOARCH;
  inherit (lib.importJSON ../mygo.json) slug version;
  target = "${GOOS}-${GOARCH}";
  artifact = "${slug}-${version}-${target}";
  media = targetPkgs.callPackage ./ffmpeg.nix { };
  engines = pkgs.callPackage ./engines.nix { inherit targetPkgs media mygo; };
  inherit (pkgs.callPackage ./source.nix { }) src goModules;

  interpreter =
    {
      amd64 = "/lib64/ld-linux-x86-64.so.2";
      arm64 = "/lib/ld-linux-aarch64.so.1";
    }
    .${GOARCH};
  runtimeInputs =
    with pkgs;
    [
      mygo
      go
      coreutils
    ]
    ++ lib.optionals isLinux [
      binutils
      patchelf
      gnutar
      gzip
      gawk
    ]
    ++ lib.optionals isWindows [
      nsis
      zip
    ]
    ++ lib.optionals isDarwin [
      cargo
      rustc
      cmake
      gnumake
    ];
  runtimeEnv = {
    CGO_ENABLED = "0";
    GOFLAGS = "-mod=vendor";
    GOPROXY = "off";
  }
  // lib.optionalAttrs isLinux {
    MYGO_LDFLAGS = "-I ${interpreter}";
  }
  // lib.optionalAttrs isDarwin {
    # Use the system SDK and compiler-rt, not the Nix SDK's link stubs.
    CC = "/usr/bin/clang";
    CXX = "/usr/bin/clang++";
    CARGO_TARGET_AARCH64_APPLE_DARWIN_LINKER = "/usr/bin/clang";
    RUSTC = lib.getExe pkgs.rustc;
    LIVEENGINE_FFMPEG_DIR = "${media}";
  };
  nativeKey = builtins.hashString "sha256" (
    builtins.toJSON {
      inherit runtimeEnv;
      tools = lib.makeBinPath runtimeInputs;
    }
  );
  build = pkgs.writeShellApplication {
    name = "build-${target}";
    inherit runtimeInputs runtimeEnv;
    text = ''
      output="$PWD/build"
      if [[ $# -gt 0 ]]; then dest=$(realpath -m -- "$1"); fi
      work=$(mktemp -d)
      trap 'rm -rf -- "$work"' EXIT
      cd "$work"
      cp -R --no-preserve=mode ${src}/. .
      ln -s ${goModules} vendor
      mkdir -p resources/${target}
      cp -RL --no-preserve=mode ${media}/share/mygospeak/* resources/${target}/
    ''
    + (
      if isDarwin then
        ''
          unset DEVELOPER_DIR SDKROOT
          SDKROOT=$(/usr/bin/xcrun --show-sdk-path)
          export SDKROOT
          cache="''${MYGO_NATIVE_CACHE:-''${XDG_CACHE_HOME:-$HOME/.cache}/mygospeak/native}"
          if [[ "$cache" == /* ]]; then
            sdkKey=$({ /usr/bin/xcrun --show-sdk-build-version; /usr/bin/clang --version; } | sha256sum)
            export MYGO_NATIVE_CACHE="$cache/${nativeKey}-''${sdkKey%% *}"
          fi
        ''
      else
        ''
          cp --no-preserve=mode ${engines}/* resources/${target}/
        ''
    )
    + ''
      mygo build -o "$output" -platform ${GOOS}/${GOARCH}
      cd "$output/${target}"
    ''
    + lib.optionalString isLinux ''
      bash ${./check-linux.sh} ${artifact}.tar.gz ${interpreter}
    ''
    + lib.optionalString isWindows ''
      mapfile -t files < .mygo-files
      zip -qr -FS ../${artifact}.zip .mygo-files "''${files[@]}"
    ''
    + ''
      if [[ $# -gt 0 ]]; then
        mkdir -p "$dest"
        cp ${lib.escapeShellArgs assets} "$dest/"
      fi
    '';
  };
  assets =
    {
      linux = [ "${artifact}.tar.gz" ] ++ lib.optional (GOARCH == "amd64") "install.sh";
      windows = [
        "../${artifact}.zip"
        "${slug}-setup-${version}-${GOARCH}.exe"
      ]
      ++ lib.optional (GOARCH == "amd64") "install.ps1";
      darwin = [ "${slug}-${version}-${GOARCH}.dmg" ];
    }
    .${GOOS};
in
{
  inherit
    build
    target
    media
    engines
    ;
  # The sandbox never receives the updater signing keys.
  dist = pkgs.runCommand "${artifact}" { } ''
    export HOME="$TMPDIR"
    ${lib.getExe build} "$out"
  '';
}
