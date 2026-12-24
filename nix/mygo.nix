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
    hash = "sha256-wYeYGqHyvI+rQh/43MiBwGrXgW9sXQ0mt5naEOoCsUs=";
  };
  sourceRoot = "github.com/egoist/mygo@${version}";
  nativeBuildInputs = [ unzip ];
  vendorHash = "sha256-Tq6OH12lbajnSy6OFUn/azz89f8b/H7w2VVa8VLTql4=";
  subPackages = [ "cmd/mygo" ];
  env.CGO_ENABLED = 0;
  doCheck = false;
  meta.mainProgram = "mygo";
}
