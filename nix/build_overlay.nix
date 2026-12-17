# some basic overlays necessary for the build
final: super: {
  # For ethermintd only: 1.26.12 fixes GO-2026-7037 in net/http; the pinned nixpkgs ships 1.26.10.
  # Other Go tools stay on go_1_26 so they come from the binary cache.
  go_1_26_12 = super.go_1_26.overrideAttrs (_old: rec {
    version = "1.26.12";
    src = final.fetchurl {
      url = "https://go.dev/dl/go${version}.src.tar.gz";
      hash = "sha256-e6hJwtfQxIXHm+RGcKNpMQbmwWrbNz2NUPkvW9EAPAE=";
    };
  });
}
