{
  description = "Bountystash - thin server-rendered Go intake app";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  };

  outputs = {
    self,
    nixpkgs,
  }: let
    systems = ["x86_64-linux" "aarch64-linux"];
    forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f system);
    # Read version from VERSION file at repo root
    version = nixpkgs.lib.trim (builtins.readFile ./VERSION);
  in {
    packages = forAllSystems (system: let
      pkgs = import nixpkgs {inherit system;};

      # One module, one dependency set: every binary below shares this hash.
      # Hash update ritual (repeat whenever go.mod or go.sum changes):
      # 1) set vendorHash = pkgs.lib.fakeHash;
      # 2) run nix build .#default;
      # 3) replace with the hash shown in the build error.
      vendorHash = "sha256-zVLALLW4ZkwYD7bJ0UOZ206fRpBJ1FnlVy/ugZI1g8k=";

      # Static (CGO_ENABLED=0) build of one cmd/ directory, with version metadata
      # baked in. Works unchanged for x86_64-linux and aarch64-linux (delphi).
      mkBinary = {
        pname,
        description,
      }:
        pkgs.buildGoModule {
          inherit pname version vendorHash;
          src = ./.;
          subPackages = ["cmd/${pname}"];

          env = {
            CGO_ENABLED = "0";
          };

          ldflags = [
            "-s"
            "-w"
            "-X github.com/shaoyanji/bountystash/internal/version.Version=${version}"
            "-X github.com/shaoyanji/bountystash/internal/version.Commit=${self.shortRev or self.dirtyShortRev or "flake"}"
            "-X github.com/shaoyanji/bountystash/internal/version.Date=unknown"
          ];

          meta = with pkgs.lib; {
            inherit description;
            platforms = platforms.linux;
            mainProgram = pname;
          };
        };

      web = mkBinary {
        pname = "web";
        description = "Thin server-rendered Go intake app";
      };
      console-api = mkBinary {
        pname = "console-api";
        description = "Backend for the bountystash.com console: contact intake and public read surface";
      };
      cve-sync = mkBinary {
        pname = "cve-sync";
        description = "Sync NVD, CISA KEV and FIRST EPSS data into Postgres";
      };
      bountystash-tui = mkBinary {
        pname = "bountystash-tui";
        description = "Keyboard-first TUI for the Bountystash backend";
      };
    in {
      inherit web console-api cve-sync bountystash-tui;
      default = web;
      tui = bountystash-tui;
      all = pkgs.symlinkJoin {
        name = "bountystash-${version}";
        paths = [web console-api cve-sync bountystash-tui];
      };
    });

    apps = forAllSystems (system: let
      bin = name: {
        type = "app";
        program = "${self.packages.${system}.${name}}/bin/${name}";
      };
    in {
      default = {
        type = "app";
        program = "${self.packages.${system}.web}/bin/web";
      };
      web = bin "web";
      console-api = bin "console-api";
      cve-sync = bin "cve-sync";
      bountystash-tui = bin "bountystash-tui";
      tui = bin "bountystash-tui";
    });

    devShells = forAllSystems (system: let
      pkgs = import nixpkgs {inherit system;};
    in {
      default = pkgs.mkShell {
        packages = with pkgs; [
          go
          gopls
          sqlc
          gcc
        ];
      };
    });
  };
}
