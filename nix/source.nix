{
  lib,
  buildGoModule,
  stdenvNoCC,
}:
let
  rust = lib.fileset.unions [
    ../internal/audioengine/rust
    ../internal/liveengine/rust
    ../internal/rust
  ];
  # MyGo builds any Rust modules it finds. Only macOS needs them in the
  # packaging tree; Linux and Windows use the cached engines as resources.
  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions (
      [
        ../go.mod
        ../go.sum
        ../mygo.json
        ../CHANGELOG.md
        ../cmd
        ../locales
        ../resources/icon.png
        ../resources/entitlements.plist
        (lib.fileset.difference ../internal rust)
      ]
      ++ lib.optionals stdenvNoCC.hostPlatform.isDarwin [
        ../Cargo.toml
        ../Cargo.lock
        rust
      ]
    );
  };
in
{
  inherit src;
  goModules =
    (buildGoModule {
      name = "mygospeak";
      inherit src;
      vendorHash = "sha256-0rEsKMefmo3tVIeD5LIto87IeCA0XoXL4Bwi1HT4fzw=";
    }).goModules;
}
