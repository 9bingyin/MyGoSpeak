{
  description = "MyGoSpeak — TeamSpeak client built with Go, MyGo, and native Rust audio/video engines";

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
          build = targetPkgs: lib.getExe (pkgs.callPackage ./nix/build.nix { inherit targetPkgs; });
          winArmPkgs = pkgs.pkgsCross.mingw-ucrt-aarch64.extend (
            _: prev: {
              windows = prev.windows // {
                pthreads = prev.windows.pthreads.overrideAttrs (old: {
                  makeFlags = (old.makeFlags or [ ]) ++ [
                    "RCFLAGS=-I${prev.windows.mingw_w64_headers}/include"
                  ];
                });
              };
            }
          );
        in
        {
          apps = {
            native = {
              meta.description = "Build the Linux or macOS release for this host";
              program = build pkgs;
            };
          }
          // lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
            windows = {
              meta.description = "Build the Windows x64 installer and portable ZIP";
              program = build pkgs.pkgsCross.mingw-msvcrt-x86_64;
            };
            windows-arm64 = {
              meta.description = "Build the Windows ARM64 installer and portable ZIP";
              program = build winArmPkgs;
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

          devShells.default = pkgs.callPackage ./nix/shell.nix { };
        };
    };
}
