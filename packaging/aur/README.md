# AUR Packages

AUR package definitions maintained in-repo, plus the verification harness run
before anything is published.

## Layout

| Path         | Kind         | Builds from                                                                       |
| ------------ | ------------ | --------------------------------------------------------------------------------- |
| `nenya/`     | source build | the goreleaser source archive attached to each release (`nenya-<version>.tar.gz`) |
| `nenya-git/` | VCS          | a git checkout of `main` (pkgver from `git describe`)                             |
| `nenya-bin`  | binary       | generated at release time by goreleaser (`.goreleaser.yml` `aurs:`)               |

Each package directory contains a `PKGBUILD` and its generated `.SRCINFO`
(regenerate with `makepkg --printsrcinfo > .SRCINFO`; the harness fails when
they drift). The three packages are mutually exclusive:
`conflicts` on each side lists the other two.

## check.sh

```
packaging/aur/check.sh <nenya|nenya-git> [--release]
```

- **snapshot mode** (default): builds `nenya` from the newest goreleaser
  snapshot source archive under `dist/` — no network and no released tag
  required. Run
  `goreleaser release --snapshot --clean --skip=publish,before,sign` first.
  Snapshot versions contain hyphens, which pkgver forbids, so the harness
  simulates a release inside a temp dir: the archive is repacked with an
  underscored version (top-level dir renamed to match) and the temp PKGBUILD's
  `pkgver`, `sha256sums`, `_commit`, `_buildtime` and `source` are rewritten.
  Committed files are never mutated.
- **release mode** (`--release`): builds from the asset named in `source=`;
  the committed `pkgver`/`sha256sums`/provenance are used as-is and makepkg
  downloads the asset and enforces the checksums. Usable only once a tag
  actually ships the source archive.

Assertions (all must pass): makepkg — including `check()`, which runs
`go test ./...` — succeeds; `pacman -Qlp` on the built package lists exactly
the nenya-bin file layout plus the LICENSE copy (`usr/bin/nenya`, both
systemd units, `etc/nenya/config.json.example`,
`usr/share/licenses/nenya/LICENSE`); the installed binary reports the stamped
version; `.SRCINFO` declares the sibling conflicts; the committed `source=`
names the goreleaser release asset; the committed `.SRCINFO` matches the
committed `PKGBUILD` byte for byte; for `nenya-git`, `.SRCINFO` declares
`provides = nenya` and the binary's `version --json` commit/build_time match
the clone the package was built from.

## Verification requirements

Arch tooling: `makepkg` and `pacman` ship in the `pacman` package (part of
`base`); a build environment additionally needs the `base-devel` group
(fakeroot & friends), `go` matching the `go.mod` directive (`GOTOOLCHAIN=local`
in the PKGBUILD fails loudly rather than downloading a toolchain mid-build),
`git` (snapshot provenance stamping; `nenya-git` builds from a git clone), and `tar` with zstd support. `namcap`
is optional and run automatically when installed; in a container:

```
podman run --rm -v "$PWD":/pkg:ro docker.io/library/archlinux:latest \
  bash -lc 'pacman -Sy --noconfirm namcap && \
    namcap /pkg/packaging/aur/nenya/PKGBUILD /pkg/packaging/aur/nenya-git/PKGBUILD'
```

## Publish flow

The committed `sha256sums=('SKIP')` placeholder in `nenya/` is intentional:
no valid checksum exists before the first release that ships a source
archive. The publisher (`packaging/aur/publish.sh`, exposed as
`mise run aur:publish`) verifies the release archive against `checksums.txt`
(fail closed on a mismatch), rewrites the `nenya/` package's `pkgver`,
`sha256sums`, `_commit` and `_buildtime` on a temp copy, regenerates
`.SRCINFO` there, refuses to publish while any checksum is still `SKIP`, and
— on a real run — installs the validated rewrite into the packaging tree
(the operator commits it; `git checkout packaging/aur/<pkg>` reverts) and
pushes to the AUR over SSH. `--dry-run` stops before the install: nothing is
pushed and the packaging tree is untouched. `nenya-git/`
is not covered by that flow: as a VCS package it carries permanent `SKIP`
checksums (standard convention) and has no publisher step — its committed
PKGBUILD is the published artifact.

## Operator flow

1. Tag the release; CI publishes it (goreleaser). `nenya/` can only be
   published once the release carries `nenya-<version>.tar.gz` and
   `checksums.txt`.
2. Verify the packages build: `mise run aur:check`.
3. **Always dry-run first**:
   `mise run aur:publish -- --dry-run` reports the exact bump
   (pkgver/pkgrel/checksums) and the prepared commits with no side effects.
4. Publish: `mise run aur:publish` — needs `AUR_KEY` in the environment or a
   loaded ssh agent; the aur.archlinux.org host key is pinned in
   `packaging/aur/aur_known_hosts`.

The publisher verifies the release archive against `checksums.txt` (fail
closed on a mismatch) and applies the pkgrel rule: same version and same
checksums on the AUR → skip (idempotent); same version with different
checksums (re-tag) → `pkgrel+1`; new version → `pkgrel=1`.

`packaging/aur/test-publish.sh` runs the publisher against an offline
fixture (bare repos + a fake release) and pins all of these behaviors.
