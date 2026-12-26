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
          subPackages = [ "cmd/twin-fm" ];
          nativeBuildInputs = [ pkgs.installShellFiles ];

          # The hash of the vendored modules. When go.mod or go.sum changes, the `nix` job of CI
          # fails and prints the new one ("got: sha256-..."): paste it here.
          vendorHash = "sha256-c+zXGyNbuwDHHDb/rj1WR6yDPPiis+yvoiyczcw8H/I=";

          env.CGO_ENABLED = "0";
          ldflags = [
            "-s"
            "-w"
            "-X github.com/meirka8/twin/internal/twin.version=unstable-${self.shortRev or self.dirtyShortRev or "dirty"}"
          ];

          # The tests of the real programs (shells, tmux, 7-Zip, a tmpfs for the cross-device
          # move) need tools and mounts the build sandbox does not have; CI runs them.
          doCheck = false;

          # The command's package is cmd/twin-fm, so Go names the binary twin-fm.
          postInstall = ''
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

        # The same file manager in a window of its own, from the nested module in gui/.
        twin-gui = pkgs.buildGoModule {
          pname = "twin-gui";
          version = "unstable-${self.shortRev or self.dirtyShortRev or "dirty"}";
          src = self;
          # gui/go.mod replaces github.com/meirka8/twin with ../. proxyVendor downloads the
          # modules instead of vendoring them: a vendor folder would hold a copy of the root
          # module, and vendorHash would change with every change of Twin's code.
          modRoot = "gui";
          proxyVendor = true;
          subPackages = [ "cmd/twin-gui" ];
          tags = [ "prod" ];

          # When gui/go.mod or gui/go.sum changes, the `nix` job of CI fails and prints the new
          # one ("got: sha256-..."): paste it here.
          vendorHash = "sha256-W+Covt6aCYhnNfQ/FRqd+LEEz3cQFgC4CBeq8/sxWAs=";

          env.CGO_ENABLED = "0";
          ldflags = [
            "-s"
            "-w"
            "-X github.com/meirka8/twin/gui/internal/host.version=unstable-${self.shortRev or self.dirtyShortRev or "dirty"}"
            # go-gui has no cgo and opens its libraries by name at run time, so nothing links
            # them in. They go into the binary's RUNPATH, not LD_LIBRARY_PATH in a wrapper,
            # which every editor, terminal and command Twin starts would inherit. The binary is
            # dynamic all the same (purego), so it also needs Nix's loader. Go's linker writes
            # both: the binary patchelf made of it crashed before main. Fonts are the system's.
            "-I ${pkgs.stdenv.cc.bintools.dynamicLinker}"
            "-r ${
              nixpkgs.lib.makeLibraryPath [
                pkgs.stdenv.cc.libc
                pkgs.wayland
                pkgs.libxkbcommon
                pkgs.libglvnd
                pkgs.libdecor
              ]
            }"
          ];
          # The fixup would cut the RUNPATH down to the folders of the libraries the binary
          # names, which is libc's alone.
          dontPatchELF = true;

          # The `gui` job of CI runs the tests.
          doCheck = false;

          postInstall = ''
            install -Dm644 ${self}/packaging/twin-gui.desktop $out/share/applications/twin-gui.desktop
          '';

          meta = {
            description = "Two-pane file manager in a window of its own";
            homepage = "https://github.com/meirka8/twin";
            license = nixpkgs.lib.licenses.mit;
            platforms = nixpkgs.lib.platforms.linux;
            mainProgram = "twin-gui";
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
