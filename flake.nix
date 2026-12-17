{
  description = "Alternative to kubectx and kubens with context isolation, multi-cluster execution and more";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      kubert =
        pkgs:
        pkgs.callPackage ./nix/package.nix {
          rev = self.rev or self.dirtyRev or "unknown";
          inherit (self) lastModifiedDate;
        };
    in
    {
      packages = forAllSystems (pkgs: {
        kubert = kubert pkgs;
        default = kubert pkgs;
      });

      overlays.default = final: _prev: { kubert = kubert final; };

      formatter = forAllSystems (pkgs: pkgs.nixfmt-tree);
    };
}
