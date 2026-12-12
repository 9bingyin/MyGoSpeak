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
          linuxRuntimeLibs = with pkgs; [
            alsa-lib
            cairo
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
                    version=$(go list -m -f '{{.Version}}' github.com/egoist/mygo)
                    go run "github.com/egoist/mygo/cmd/mygo@$version" build -platform windows/amd64
                    cd build/windows-amd64
                    zip -q -FS ../teamspeak-client-windows-amd64.zip -@ < .mygo-files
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
              export LD_LIBRARY_PATH="${lib.makeLibraryPath linuxRuntimeLibs}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
            '';
          };
        };
    };
}
