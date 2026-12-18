# some basic overlays necessary for the build
final: super: {
  # For ethermintd only: cosmos-sdk needs 1.26.11 and the flake's pinned nixpkgs (26.05) ships 1.26.10.
  # Other Go tools stay on go_1_26 so they come from the binary cache.
  go_1_26_11 = super.go_1_26.overrideAttrs (_old: rec {
    version = "1.26.11";
    src = final.fetchurl {
      url = "https://go.dev/dl/go${version}.src.tar.gz";
      hash = "sha256-1EEBsP8n7SpMda1GwXucdDWSCeLrLKfJ32y0/baOGWk=";
    };
  });
}
