{
  lib,
  buildGoModule,
  fetchurl,
  unzip,
}:
let
  version = builtins.head (
    builtins.match ".*github.com/egoist/mygo (v[^[:space:]]+).*" (builtins.readFile ../go.mod)
  );
in
buildGoModule {
  pname = "mygo";
  inherit version;
  src = fetchurl {
    url = "https://proxy.golang.org/github.com/egoist/mygo/@v/${version}.zip";
    hash = "sha256-lH/eCK3Hiirva8aPTfJC/hMUg9/Faze2qtpNGxcfx5Y=";
  };
  sourceRoot = "github.com/egoist/mygo@${version}";
  nativeBuildInputs = [ unzip ];
  vendorHash = "sha256-YBLIc1r+jbFkXFiGRrXmY1SOQvk+Xmxglx3MsblkyQk=";
  subPackages = [ "cmd/mygo" ];
  env.CGO_ENABLED = 0;
  doCheck = false;
  meta.mainProgram = "mygo";
}
