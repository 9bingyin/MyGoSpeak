{
  description = "MyGoSpeak — TeamSpeak client built with Go, MyGo, and native Rust audio/video engines";

  nixConfig = {
    extra-substituters = [ "https://mygospeak.cachix.org" ];
    extra-trusted-public-keys = [
      "mygospeak.cachix.org-1:wUNQngU+rbvD6jJA1uIUCtTaaRJS0o2d0xoq7nxaPA4="
    ];
  };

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
    inputs@{ flake-parts, ... }:
    flake-parts.lib.mkFlake { inherit inputs; } {
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];

      imports = [
        flake-parts.flakeModules.partitions
        ./nix/flake-module.nix
      ];

      partitionedAttrs = {
        checks = "dev";
        devShells = "dev";
        formatter = "dev";
      };
      partitions.dev.module = ./nix/shell.nix;
    };
}
