{
  description = "TeamSpeak client built with Go and MyGo";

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
            cairo
            fontconfig
            gdk-pixbuf
            glib
            gtk3
            harfbuzz
            libayatana-appindicator
            libepoxy
            libpulseaudio
            pango
          ];
        in
        {
          treefmt = {
            projectRootFile = "flake.nix";
            settings.global.excludes = [ ".agents/**" ];
            programs = {
              gofmt.enable = true;
              nixfmt.enable = true;
              prettier.enable = true;
            };
          };

          devShells.default = pkgs.mkShellNoCC {
            CGO_ENABLED = "0";

            packages = with pkgs; [
              bun
              delve
              go
              gopls
            ];

            shellHook = lib.optionalString pkgs.stdenv.hostPlatform.isLinux ''
              export LD_LIBRARY_PATH="${lib.makeLibraryPath linuxRuntimeLibs}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
            '';
          };
        };
    };
}
