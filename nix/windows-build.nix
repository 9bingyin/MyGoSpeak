{
  writeShellApplication,
  go,
  cargo,
  cmake,
  gnumake,
  nsis,
  zip,
  stdenv,
  windows,
  windowsFFmpeg,
}:
writeShellApplication {
  name = "build-windows";
  runtimeInputs = [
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
  runtimeEnv = {
    CGO_ENABLED = "0";
    RUSTC = "${windows.buildPackages.rustc}/bin/rustc";
    CC_x86_64_pc_windows_gnu = "${windows.stdenv.cc.targetPrefix}gcc";
    CXX_x86_64_pc_windows_gnu = "${windows.stdenv.cc.targetPrefix}g++";
    AR_x86_64_pc_windows_gnu = "${windows.stdenv.cc.targetPrefix}ar";
    CFLAGS_x86_64_pc_windows_gnu = "-L${windows.windows.mcfgthreads}/lib";
    CXXFLAGS_x86_64_pc_windows_gnu = "-L${windows.windows.mcfgthreads}/lib";
    CARGO_TARGET_X86_64_PC_WINDOWS_GNU_LINKER = "${windows.stdenv.cc.targetPrefix}gcc";
    CARGO_TARGET_X86_64_PC_WINDOWS_GNU_RUSTFLAGS = "-L native=${windows.windows.pthreads}/lib -L native=${windows.windows.mcfgthreads}/lib -C link-arg=-static";
    LIVEENGINE_FFMPEG_DIR = "${windowsFFmpeg}";
  };
  text = ''
    res="$PWD/resources/windows-amd64"
    mkdir -p "$res"
    copied=()
    cleanup() {
      if (( ''${#copied[@]} )); then
        rm -f -- "''${copied[@]}"
      fi
    }
    trap cleanup EXIT

    for f in "$LIVEENGINE_FFMPEG_DIR"/bin/*.dll; do
      dst="$res/$(basename "$f")"
      cp -L "$f" "$dst"
      chmod u+w "$dst"
      copied+=("$dst")
    done

    version=$(go list -m -f '{{.Version}}' github.com/egoist/mygo)
    go run "github.com/egoist/mygo/cmd/mygo@$version" build -platform windows/amd64
    cd build/windows-amd64
    zip -qr -FS ../teamspeak-client-windows-amd64.zip -@ < .mygo-files
  '';
}
