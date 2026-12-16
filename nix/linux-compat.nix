{
  lib,
  stdenv,
  overrideCC,
  wrapCCWith,
  wrapBintoolsWith,
  zig,
  binutils-unwrapped,
  x264,
  x265,
  svt-av1,
  dav1d,
  libva-minimal,
}:
let
  noLibc = {
    libc = null;
    noLibc = true;
  };
  cc = wrapCCWith (
    noLibc
    // {
      cc = zig.cc-unwrapped;
      bintools = wrapBintoolsWith (noLibc // { bintools = zig.bintools-unwrapped; });
      extraPackages = [ ];
      nixSupport.cc-cflags = [
        "-target"
        "${stdenv.hostPlatform.uname.processor}-linux-gnu.2.35"
      ];
      # Configure probes run inside the Nix sandbox, unlike the shipped DSOs.
      nixSupport.cc-ldflags = [
        "-dynamic-linker"
        stdenv.cc.bintools.dynamicLinker
      ];
    }
  );
  compat = overrideCC stdenv cc;
  build =
    pkg:
    (pkg.override { stdenv = compat; }).overrideAttrs (prev: {
      doCheck = false;
      nativeBuildInputs = prev.nativeBuildInputs ++ [ binutils-unwrapped ];
    });
in
{
  stdenv = compat;
  x264 = build x264;
  # Liveengine feeds the encoder 8-bit I420 or NV12 frames.
  x265 =
    (build (
      x265.override {
        multibitdepthSupport = false;
        numaSupport = false;
        cliSupport = false;
        unittestsSupport = false;
      }
    )).overrideAttrs
      (
        prev:
        {
          # nixpkgs sets ENABLE_SHARED in preConfigure and removes the static archive on install.
          preConfigure = prev.preConfigure + ''
            cmakeFlagsArray+=("-DENABLE_SHARED=OFF" "-DENABLE_PIC=ON")
          '';
          postInstall = "";
        }
        // lib.optionalAttrs stdenv.hostPlatform.isAarch64 {
          # Zig's cc driver rejects GCC-style -march=armv8*/armv9* flags on aarch64.
          postPatch = (prev.postPatch or "") + ''
            substituteInPlace CMakeLists.txt \
              --replace-fail '"-march=armv8-a"' '"-mcpu=generic"' \
              --replace-fail '"-march=armv8.2-a+dotprod"' '"-mcpu=generic+dotprod"' \
              --replace-fail '"-march=armv8.2-a+dotprod+i8mm"' '"-mcpu=generic+dotprod+i8mm"' \
              --replace-fail '"-march=armv8.2-a+dotprod+i8mm+sve"' '"-mcpu=generic+dotprod+i8mm+sve"' \
              --replace-fail '"-march=armv9-a+i8mm+sve2"' '"-mcpu=generic+v9a+i8mm+sve2"' \
              --replace-fail '"-march=armv9-a+i8mm+sve2-bitperm"' '"-mcpu=generic+v9a+i8mm+sve2+sve2_bitperm"'
          '';
        }
      );
  svt-av1 = (build svt-av1).overrideAttrs (
    prev:
    {
      cmakeFlags = [
        "-DBUILD_SHARED_LIBS=OFF"
        "-DCMAKE_POSITION_INDEPENDENT_CODE=ON"
        "-DSVT_AV1_LTO=OFF"
        "-DBUILD_APPS=OFF"
        "-DREPRODUCIBLE_BUILDS=ON"
      ];
    }
    // lib.optionalAttrs stdenv.hostPlatform.isAarch64 {
      postPatch = (prev.postPatch or "") + ''
        substituteInPlace \
          CMakeLists.txt \
          Source/Lib/ASM_NEON_DOTPROD/CMakeLists.txt \
          Source/Lib/ASM_NEON_I8MM/CMakeLists.txt \
          Source/Lib/ASM_SVE/CMakeLists.txt \
          Source/Lib/ASM_SVE2/CMakeLists.txt \
          --replace-quiet '-march=armv8.2-a+dotprod+i8mm+sve' '-mcpu=generic+dotprod+i8mm+sve' \
          --replace-quiet '-march=armv8.2-a+dotprod+i8mm' '-mcpu=generic+dotprod+i8mm' \
          --replace-quiet '-march=armv8.2-a+dotprod' '-mcpu=generic+dotprod' \
          --replace-quiet '-march=armv8-a+crc' '-mcpu=generic+crc' \
          --replace-quiet '-march=armv9-a+i8mm+sve2' '-mcpu=generic+v9a+i8mm+sve2'
      '';
    }
  );
  dav1d = build dav1d;
  # Compile against Ubuntu 24.04's VA-API, but load the user's driver stack at runtime.
  libva-minimal = libva-minimal.overrideAttrs (
    final: prev: {
      version = "2.20.0";
      src = prev.src.override {
        rev = final.version;
        hash = "sha256-ENAsytjqvS8xHZyZLPih3bzBgQ1f/j+s3dWZs1GTWHs=";
      };
    }
  );
}
