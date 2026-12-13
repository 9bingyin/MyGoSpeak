{
  description = "TeamSpeak client built with Go, MyGo, and native Rust audio/video engines";

  inputs = {
    nixpkgs.url = "https://channels.nixos.org/nixpkgs-unstable/nixexprs.tar.zst";
    flake-parts = {
      url = "github:hercules-ci/flake-parts";
      inputs.nixpkgs-lib.follows = "nixpkgs";
    };
    treefmt-nix = {
      url = "github:numtide/treefmt-nix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    inputs:
    inputs.flake-parts.lib.mkFlake { inherit inputs; } {
      imports = [ inputs.treefmt-nix.flakeModule ];
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];

      perSystem =
        { pkgs, lib, ... }:
        let
          windows = pkgs.pkgsCross.mingw-msvcrt-x86_64;
          windowsFFmpeg = windows.stdenv.mkDerivation {
            pname = "ffmpeg-live-windows";
            version = pkgs.ffmpeg.version;
            src = pkgs.ffmpeg.src;
            depsBuildBuild = [ pkgs.buildPackages.stdenv.cc ];
            nativeBuildInputs = [
              pkgs.nasm
              windows.buildPackages.pkg-config
              pkgs.perl
            ];
            buildInputs = [
              windows.openh264
              windows.dav1d
              windows.nv-codec-headers-12
              pkgs.amf-headers
            ];
            NIX_CFLAGS_COMPILE = "-I${pkgs.amf-headers}/include";
            configureFlags = [
              "--arch=x86_64"
              "--target-os=mingw32"
              "--cross-prefix=x86_64-w64-mingw32-"
              "--host-cc=${pkgs.buildPackages.stdenv.cc}/bin/cc"
              "--pkg-config=x86_64-w64-mingw32-pkg-config"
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
          };
          windowsMedia = pkgs.runCommand "ffmpeg-live-windows-dlls" { } ''
            mkdir -p "$out"
            for f in ${windowsFFmpeg}/bin/*.dll; do
              cp -L "$f" "$out/"
            done
          '';
          linuxRuntimeLibs = with pkgs; [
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
          ];
        in
        {
          apps = lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
            windows = {
              type = "app";
              meta.description = "Build the Windows x64 installer and portable ZIP";
              program = lib.getExe (
                pkgs.writeShellApplication {
                  name = "build-windows";
                  runtimeInputs = with pkgs; [
                    go
                    gitMinimal
                    cargo
                    cmake
                    gnumake
                    nsis
                    zip
                    stdenv.cc
                    windows.stdenv.cc
                    windows.stdenv.cc.bintools
                  ];
                  text = ''
                    bash scripts/prepare-sdk.sh
                    export CGO_ENABLED=0
                    export RUSTC=${windows.buildPackages.rustc}/bin/rustc
                    export CC_x86_64_pc_windows_gnu=x86_64-w64-mingw32-gcc
                    export CXX_x86_64_pc_windows_gnu=x86_64-w64-mingw32-g++
                    export AR_x86_64_pc_windows_gnu=x86_64-w64-mingw32-ar
                    export CFLAGS_x86_64_pc_windows_gnu="-L${windows.windows.mcfgthreads}/lib"
                    export CXXFLAGS_x86_64_pc_windows_gnu=$CFLAGS_x86_64_pc_windows_gnu
                    export CARGO_TARGET_X86_64_PC_WINDOWS_GNU_LINKER=$CC_x86_64_pc_windows_gnu
                    export CARGO_TARGET_X86_64_PC_WINDOWS_GNU_RUSTFLAGS="-L native=${windows.windows.pthreads}/lib -L native=${windows.windows.mcfgthreads}/lib -C link-arg=-static"
                    export LIVEENGINE_FFMPEG_DIR="${windowsFFmpeg}"
                    res="$PWD/resources/windows-amd64"
                    mkdir -p "$res"
                    copied=()
                    cleanup() {
                      for f in "''${copied[@]}"; do
                        rm -f "$f"
                      done
                    }
                    trap cleanup EXIT
                    for f in ${windowsMedia}/*.dll; do
                      dst="$res/$(basename "$f")"
                      cp "$f" "$dst"
                      chmod u+w "$dst"
                      copied+=( "$dst" )
                    done
                    version=$(go list -m -f '{{.Version}}' github.com/egoist/mygo)
                    go run "github.com/egoist/mygo/cmd/mygo@$version" build -platform windows/amd64
                    cd build/windows-amd64
                    zip -qr -FS ../teamspeak-client-windows-amd64.zip -@ < .mygo-files
                  '';
                }
              );
            };
          };

          treefmt = {
            projectRootFile = "flake.nix";
            settings.global.excludes = [
              ".agents/**"
              ".deps/**"
              "**/mygo.rs"
              "**/*_native.go"
              "**/target/**"
            ];
            programs = {
              gofmt.enable = true;
              nixfmt.enable = true;
              prettier.enable = true;
              rustfmt.enable = true;
            };
          };

          devShells.default = pkgs.mkShell {
            CGO_ENABLED = "0";

            nativeBuildInputs = lib.optionals pkgs.stdenv.hostPlatform.isLinux [
              pkgs.pkg-config
            ];

            buildInputs = lib.optionals pkgs.stdenv.hostPlatform.isLinux [
              pkgs.alsa-lib
              pkgs.ffmpeg.dev
              pkgs.libopus
              pkgs.libva
              pkgs.libx11
              pkgs.pipewire.dev
            ];

            packages =
              with pkgs;
              [
                bun
                cargo
                clippy
                delve
                gitMinimal
                go
                gopls
                rustc
                rustfmt
              ]
              ++ lib.optional pkgs.stdenv.hostPlatform.isDarwin cmake;

            shellHook = ''
              bash scripts/prepare-sdk.sh || exit 1
            ''
            + lib.optionalString pkgs.stdenv.hostPlatform.isLinux ''
              export LD_LIBRARY_PATH="${lib.makeLibraryPath linuxRuntimeLibs}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
            '';
          };
        };
    };
}
