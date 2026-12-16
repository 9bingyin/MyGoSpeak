{ lib, ... }:
{
  perSystem =
    { config, pkgs, ... }:
    let
      inherit (pkgs.stdenv.hostPlatform) isLinux;
      mygo = pkgs.callPackage ./mygo.nix { };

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

      release = targetPkgs: pkgs.callPackage ./build.nix { inherit targetPkgs mygo; };
      targets = {
        native = release pkgs;
      }
      // lib.optionalAttrs isLinux {
        windows = release pkgs.pkgsCross.mingw-msvcrt-x86_64;
        windows-arm64 = release winArmPkgs;
      };
    in
    {
      apps = lib.mapAttrs (_: t: {
        meta.description = "Build the MyGoSpeak release for ${t.target}";
        program = lib.getExe t.build;
      }) targets;

      packages = {
        inherit mygo;
      }
      // lib.concatMapAttrs (
        name: t:
        {
          "ffmpeg-${name}" = t.media;
        }
        // lib.optionalAttrs isLinux {
          "engines-${name}" = t.engines;
          "mygospeak-${t.target}" = t.dist;
        }
      ) targets
      // lib.optionalAttrs isLinux {
        mygospeak = pkgs.callPackage ./package.nix {
          inherit (targets.native) dist;
        };
        default = config.packages.mygospeak;
        dist = pkgs.symlinkJoin {
          name = "mygospeak-dist";
          paths = lib.mapAttrsToList (_: t: t.dist) targets;
        };
      };
    };
}
