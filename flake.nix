{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs = { self, flake-utils, nixpkgs }:
    flake-utils.lib.eachDefaultSystem (system:
      let
        pkgs = import nixpkgs { inherit system; };
      in
        {
          devShell = pkgs.mkShell {
            buildInputs = with pkgs; [ go ];
          };
          packages.default = pkgs.buildGoModule {
            pname = "xmit";
            version = "0.5.4";
            src = ./.;
            vendorHash = "sha256-f2n47pxN3T6JPQsNVOzVfUGWOcciIjHpBt+/zt+DdlQ=";
          };
        }
    );
}
