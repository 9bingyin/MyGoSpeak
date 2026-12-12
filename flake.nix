{
  description = "TeamSpeak client built with Go, MyGo, and Rust audio engine";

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
          mediaPlugins = with pkgs.gst_all_1; [
            gstreamer
            gst-plugins-base
            gst-plugins-good
            gst-plugins-bad
            gst-plugins-ugly
            gst-libav
            gst-plugins-rs
            pkgs.pipewire
          ];
          gstInstaller = pkgs.fetchurl {
            url = "https://gstreamer.freedesktop.org/data/pkg/windows/1.26.10/msvc/gstreamer-1.0-msvc-x86_64-1.26.10.msi";
            sha256 = "a863bf3faa49e9f33bd3cc42967b473482d4dc98655ed95cba1ac59f26fb0cfb";
          };
          windowsMedia =
            pkgs.runCommand "gstreamer-live-windows"
              {
                nativeBuildInputs = [
                  pkgs.msitools
                  pkgs.binutils
                ];
              }
              ''
                mkdir tmp
                msiextract -C tmp ${gstInstaller} >/dev/null
                cd tmp/PFiles64/gstreamer/1.0/msvc_x86_64
                mkdir -p "$out"/bin
                cp --parents libexec/gstreamer-1.0/gst-plugin-scanner.exe bin/{gstapp-1.0-0,openh264-7}.dll "$out"
                cp --parents lib/gstreamer-1.0/gst{app,coreelements,videobox,videoconvertscale,videorate,videoparsersbad,d3d11,d3d12,mediafoundation,wasapi2,opus,audioconvert,audioresample,volume,rtp,rtpmanager,rsrtp,x264,x265,openh264,nvcodec,amfcodec,qsv,libav,dav1d,svtav1,rav1e}.dll "$out"
                # Follow PE imports to ship only the runtime needed by these plugins.
                shopt -s nocaseglob
                pending=( "$out"/{lib,libexec}/gstreamer-1.0/* "$out"/bin/* )
                while (( ''${#pending[@]} )); do
                  mapfile -t imports < <(objdump -p "''${pending[@]}" | awk '/DLL Name:/ {print $3}' | sort -fu)
                  pending=()
                  for dll in "''${imports[@]}"; do
                    for file in bin/''${dll%.*}.[dD][lL][lL]; do
                      if [[ -f $file && ! -e $out/$file ]]; then
                        cp "$file" "$out/bin/"
                        pending+=( "$file" )
                      fi
                    done
                  done
                done
              '';
          linuxRuntimeLibs = with pkgs; [
            alsa-lib
            cairo
            fontconfig
            gdk-pixbuf
            glib
            gst_all_1.gstreamer
            gst_all_1.gst-plugins-base
            gtk4
            harfbuzz
            libepoxy
            libglvnd
            libopus
            libpulseaudio
            libsecret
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
                    export CGO_ENABLED=0
                    export RUSTC=${windows.buildPackages.rustc}/bin/rustc
                    export CC_x86_64_pc_windows_gnu=x86_64-w64-mingw32-gcc
                    export CXX_x86_64_pc_windows_gnu=x86_64-w64-mingw32-g++
                    export AR_x86_64_pc_windows_gnu=x86_64-w64-mingw32-ar
                    export CFLAGS_x86_64_pc_windows_gnu="-L${windows.windows.mcfgthreads}/lib"
                    export CXXFLAGS_x86_64_pc_windows_gnu=$CFLAGS_x86_64_pc_windows_gnu
                    export CARGO_TARGET_X86_64_PC_WINDOWS_GNU_LINKER=$CC_x86_64_pc_windows_gnu
                    export CARGO_TARGET_X86_64_PC_WINDOWS_GNU_RUSTFLAGS="-L native=${windows.windows.pthreads}/lib -L native=${windows.windows.mcfgthreads}/lib -C link-arg=-static"
                    media="$PWD/resources/windows-amd64/gstreamer"
                    mkdir -p resources/windows-amd64
                    mkdir "$media"
                    trap 'rm -rf "$media"' EXIT
                    cp -R ${windowsMedia}/. "$media/"
                    chmod -R u+w "$media"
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
              pkgs.libopus
            ];

            packages =
              with pkgs;
              [
                bun
                cargo
                clippy
                delve
                go
                gopls
                rustc
                rustfmt
              ]
              ++ lib.optional pkgs.stdenv.hostPlatform.isDarwin cmake;

            shellHook = lib.optionalString pkgs.stdenv.hostPlatform.isLinux ''
              export GST_PLUGIN_SYSTEM_PATH_1_0="${lib.makeSearchPath "lib/gstreamer-1.0" (map lib.getLib mediaPlugins)}''${GST_PLUGIN_SYSTEM_PATH_1_0:+:$GST_PLUGIN_SYSTEM_PATH_1_0}"
              export LD_LIBRARY_PATH="${lib.makeLibraryPath linuxRuntimeLibs}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
            '';
          };
        };
    };
}
