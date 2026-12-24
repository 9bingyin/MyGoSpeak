set -euo pipefail
export LC_ALL=C
archive=$1
loader=$2
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
tar -xzf "$archive" -C "$stage"
cd "$stage"

fail() {
  echo "$file: $*" >&2
  exit 1
}

for file in mygospeak libAudioengine.so libLiveengine.so ffmpeg/*.so.*; do
  headers=$(readelf -lW "$file")
  if [[ $file == mygospeak ]]; then
    [[ $(patchelf --print-interpreter "$file") == "$loader" ]] || fail 'unexpected ELF interpreter'
    rpath=''
  else
    [[ $headers != *INTERP* ]] || fail 'unexpected ELF interpreter on shared library'
    rpath=\$ORIGIN
    if [[ $file != ffmpeg/* ]]; then rpath+=/ffmpeg; fi
  fi
  [[ $(patchelf --print-rpath "$file") == "$rpath" ]] || fail 'unexpected library search path'
  needed=$(patchelf --print-needed "$file")
  for lib in $needed; do
    case "$lib" in
      libc.so.6|libm.so.6|libdl.so.2|libpthread.so.0|librt.so.1|"${loader##*/}") ;;
      libasound.so.2|libpipewire-0.3.so.0|libX11.so.6|libXrandr.so.2|libdrm.so.2|libva.so.2|libva-drm.so.2) ;;
      *) [[ $lib != */* && -f ffmpeg/$lib ]] || fail "unbundled dependency: $lib" ;;
    esac
  done
  readelf -V "$file" | awk '/Name: GLIBC/ {print $3}' | while read -r version; do
    [[ $version =~ ^GLIBC_2\.([0-9]+)(\.[0-9]+)?$ && ${BASH_REMATCH[1]} -le 35 ]] || fail "unsupported ABI: $version"
  done
done
