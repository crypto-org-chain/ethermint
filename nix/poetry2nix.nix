{ sources, bootstrapPkgs }:
# poetry2nix patched to evaluate on the pinned nixpkgs.
# The riscv64 entry is missing from its vendored pep599.nix: some Python packages
# now ship riscv64 wheels, which this older poetry2nix cannot evaluate.
final: prev:
let
  patched = bootstrapPkgs.applyPatches {
    name = "poetry2nix-with-riscv64";
    src = sources.poetry2nix;
    postPatch = ''
          substituteInPlace vendor/pyproject.nix/lib/pep599.nix \
            --replace 'manyLinuxTargetMachines = {' \
                      'manyLinuxTargetMachines = { riscv64 = "riscv64";'
          # nixpkgs 26.05 dropped the `tomli` argument from the `build` and
          # `pyproject-hooks` python modules (Python 3.11+ ships tomllib), so these
          # poetry2nix bootstrap overrides fail with "called with unexpected argument
          # 'tomli'". Drop tomli from those overrides.
          substituteInPlace overrides/default.nix \
            --replace-fail 'inherit (final) buildPythonPackage flit-core packaging pyproject-hooks tomli;' \
                           'inherit (final) buildPythonPackage flit-core packaging pyproject-hooks;' \
            --replace-fail 'inherit (final) buildPythonPackage flit-core tomli;' \
                           'inherit (final) buildPythonPackage flit-core;'
          # nixpkgs 26.11 removed the `isPy2` and `isPy27` flags; Python 2 is gone, so they are always false.
          substituteInPlace mk-poetry-dep.nix \
            --replace-fail '(!pythonPackages.isPy27)' 'true'
          # nixpkgs 26.11 treats an empty list substitution as unset and fails the hook build; pass a string.
          substituteInPlace hooks/default.nix \
            --replace-fail 'pythonPath = lib.optional (lib.versionOlder python.version "3.9") unparser;' \
                           'pythonPath = lib.optionalString (lib.versionOlder python.version "3.9") "''${unparser}";'
          # nixpkgs 26.11 also removed `meld3`, which supervisor 4.x no longer needs.
          substituteInPlace overrides/default.nix \
            --replace-fail 'final.python.isPy2' 'false' \
            --replace-fail 'final.isPy27' 'false' \
            --replace-fail '            final.meld3
      ' ""
    '';
  };
  base = import "${patched}/overlay.nix" final prev;
in
base
// {
  # nixpkgs 26.05 removed fetchCargoTarball, which poetry2nix's rpds-py override still calls.
  poetry2nix = base.poetry2nix.overrideScope (
    p2nFinal: p2nPrev: {
      defaultPoetryOverrides = p2nPrev.defaultPoetryOverrides.extend (
        pyFinal: pyPrev: {
          rpds-py = pyPrev.rpds-py.overridePythonAttrs (
            old:
            if old.src.isWheel or false then
              { }
            else
              {
                cargoDeps = final.rustPlatform.fetchCargoVendor {
                  inherit (old) src;
                  name = "${old.pname}-${old.version}-cargo-vendor.tar.gz";
                  hash = "sha256-npvJz6PMHWzPkI0LVNeiMsZVxmwR6uzjlhBPMCCrFfw=";
                };
              }
          );
        }
      );
    }
  );
}
