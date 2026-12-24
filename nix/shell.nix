{ inputs, lib, ... }:
{
  imports = [ inputs.treefmt-nix.flakeModule ];

  perSystem =
    { pkgs, config, ... }:
    let
      inherit (pkgs.stdenv.hostPlatform) isLinux isDarwin;
      inherit (config.packages) mygo;
      runtimeLibs = config.packages.mygospeak.runtimeLibs or [ ];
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
        env.CGO_ENABLED = "0";
        buildInputs =
          with pkgs;
          lib.optionals isLinux [
            alsa-lib
            ffmpeg.dev
            libva
            libx11
            libxrandr
            pipewire.dev
          ]
          ++ lib.optional isDarwin apple-sdk_15;

        packages =
          with pkgs;
          [
            mygo
            bun
            cargo
            clippy
            cmake
            delve
            go
            golangci-lint
            gopls
            rust-analyzer
            rustc
            rustfmt
          ]
          ++ lib.optional isLinux pkg-config;

        shellHook = lib.optionalString isLinux ''
          export LD_LIBRARY_PATH="${
            lib.makeLibraryPath ([ pkgs.ffmpeg ] ++ runtimeLibs)
          }''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
        '';
      };
    };
}
