{
  description = "Twin: a two-pane terminal file manager";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forAll = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAll (pkgs: rec {
        twin-fm = pkgs.buildGoModule {
          pname = "twin-fm";
          # A flake has no tag to read: the version is the commit, which `twin-fm --version` prints.
          version = "unstable-${self.shortRev or self.dirtyShortRev or "dirty"}";
          src = self;
          subPackages = [ "." ];
          nativeBuildInputs = [ pkgs.installShellFiles ];

          # The hash of the vendored modules. When go.mod or go.sum changes, the `nix` job of CI
          # fails and prints the new one ("got: sha256-..."): paste it here.
          vendorHash = "sha256-c+zXGyNbuwDHHDb/rj1WR6yDPPiis+yvoiyczcw8H/I=";

          env.CGO_ENABLED = "0";
          ldflags = [
            "-s"
            "-w"
            "-X main.version=unstable-${self.shortRev or self.dirtyShortRev or "dirty"}"
          ];

          # The tests of the real programs (shells, tmux, 7-Zip, a tmpfs for the cross-device
          # move) need tools and mounts the build sandbox does not have; CI runs them.
          doCheck = false;

          # The module is named twin, so Go names the binary twin; the command is twin-fm.
          postInstall = ''
            mv $out/bin/twin $out/bin/twin-fm
            installManPage twin-fm.1
          '';

          meta = {
            description = "Two-pane terminal file manager";
            homepage = "https://github.com/meirka8/twin";
            license = nixpkgs.lib.licenses.mit;
            platforms = nixpkgs.lib.platforms.linux;
            mainProgram = "twin-fm";
          };
        };
        default = twin-fm;
      });

      apps = forAll (pkgs: {
        default = {
          type = "app";
          program = "${self.packages.${pkgs.system}.default}/bin/twin-fm";
        };
      });

      devShells = forAll (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [
            go
            golangci-lint
            goreleaser
          ];
        };
      });
    };
}
