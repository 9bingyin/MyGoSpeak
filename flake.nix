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
            libx11
            pango
            pipewire
            vulkan-loader
          ];
        in
        {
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

            packages = with pkgs; [
              bun
              cargo
              clippy
              delve
              go
              gopls
              rustc
              rustfmt
            ];

            shellHook = lib.optionalString pkgs.stdenv.hostPlatform.isLinux ''
              export LD_LIBRARY_PATH="${lib.makeLibraryPath linuxRuntimeLibs}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
            '';
          };
        };
    };
}
