#!/usr/bin/env bash
# AUR packaging check harness for the nenya source packages (NENYA-444/445).
#
# Usage:
#   packaging/aur/check.sh <nenya|nenya-git> [--release]
#
# Modes:
#   snapshot (default)  builds `nenya` from the newest goreleaser snapshot
#                       source archive under dist/ (no network). Snapshot
#                       versions contain hyphens, which pkgver forbids, so
#                       the harness simulates a release: it repacks the
#                       archive with an underscored version (top-level dir
#                       renamed to match), rewrites pkgver/sha256sums/
#                       _commit/_buildtime/source in a TEMP copy of the
#                       committed PKGBUILD — committed files are never
#                       mutated.
#   --release           builds `nenya` from the release asset named in
#                       source=; the committed pkgver/sha256sums/provenance
#                       are used as-is and makepkg enforces the checksums
#                       (SKIP entries skip integrity until the publisher
#                       writes real values). Usable only once a tag
#                       actually ships the source archive.
#
# For `nenya-git` the mode flags are ignored: makepkg clones the repository
# and pkgver() derives the version from git describe.
#
# The script refuses root (makepkg refuses root) and needs: bash, makepkg,
# pacman, tar (with zstd support), git and go (installed via pacman so the
# makedepends check passes), and optionally namcap (run automatically when
# present).
set -euo pipefail

if [ "$(id -u)" -eq 0 ]; then
	echo "check.sh: refusing to run as root (makepkg refuses root)" >&2
	exit 1
fi

fail() {
	echo "check.sh: FAIL $*" >&2
	exit 1
}
ok() {
	echo "check.sh: ok   $*"
}

if [ "$#" -lt 1 ]; then
	echo "usage: check.sh <nenya|nenya-git> [--release]" >&2
	exit 2
fi

PKG="$1"
shift || true
MODE="snapshot"
case "${1:-}" in
"") ;;
--release) MODE="release"; shift ;;
*) fail "unknown option: '$1' (expected --release or nothing)" ;;
esac
if [ "$#" -gt 0 ]; then
	fail "unexpected extra argument: '$1'"
fi

# preflight: surface missing tooling with a clear message instead of a
# cryptic abort deep inside a pipeline
for tool in makepkg pacman tar git go; do
	command -v "$tool" >/dev/null 2>&1 || fail "required tool not found in PATH: $tool"
done

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PKGDIR="$ROOT/packaging/aur/$PKG"

case "$PKG" in
nenya) SIBLINGS=(nenya-bin nenya-git) ;;
nenya-git) SIBLINGS=(nenya nenya-bin) ;;
*) fail "unknown package: $PKG (expected nenya or nenya-git)" ;;
esac

if [ ! -f "$PKGDIR/PKGBUILD" ]; then
	fail "$PKGDIR/PKGBUILD missing"
fi
if [ ! -f "$PKGDIR/.SRCINFO" ]; then
	fail "$PKGDIR/.SRCINFO missing"
fi

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# --- static assertions over the committed metadata -------------------------

for conflict in "${SIBLINGS[@]}"; do
	if ! grep -qE "^[[:space:]]*conflicts = $conflict$" "$PKGDIR/.SRCINFO"; then
		fail "$PKG/.SRCINFO does not declare conflicts = $conflict"
	fi
done
ok ".SRCINFO conflicts declare the sibling packages"

if [ "$PKG" = "nenya-git" ]; then
	if ! grep -qE "^[[:space:]]*provides = nenya$" "$PKGDIR/.SRCINFO"; then
		fail "$PKG/.SRCINFO does not declare provides = nenya"
	fi
	ok ".SRCINFO provides nenya"
fi

# the release URL must derive pkgver from the tag and name the goreleaser
# source archive exactly (nenya-<version>.tar.gz, Phase 001 contract)
if [ "$PKG" = "nenya" ]; then
	# shellcheck disable=SC2016  # $pkgver is intentionally literal here (grep -E)
	if ! grep -qE '^source=.*releases/download/v\$pkgver/nenya-\$pkgver\.tar\.gz' "$PKGDIR/PKGBUILD"; then
		fail "$PKG/PKGBUILD source= does not name the goreleaser source archive (releases/download/v\$pkgver/nenya-\$pkgver.tar.gz)"
	fi
	ok "source= names the goreleaser release asset"
fi

# the committed .SRCINFO must be in sync with the committed PKGBUILD
mkdir -p "$TMP/sync"
cp "$PKGDIR/PKGBUILD" "$TMP/sync/PKGBUILD"
if ! (cd "$TMP/sync" && makepkg --printsrcinfo >generated.srcinfo); then
	fail "makepkg --printsrcinfo failed (does the PKGBUILD parse?)"
fi
if ! diff -u "$PKGDIR/.SRCINFO" "$TMP/sync/generated.srcinfo" >&2; then
	fail "committed .SRCINFO is stale; regenerate with: makepkg --printsrcinfo"
fi
ok ".SRCINFO is in sync with PKGBUILD"

# --- prepare the build directory -------------------------------------------

WORKDIR="$TMP/build"
mkdir -p "$WORKDIR"
EXPECTED_VER=""
if [ "$PKG" = "nenya" ]; then
	cp "$PKGDIR/PKGBUILD" "$WORKDIR/PKGBUILD"
	if [ "$MODE" = "snapshot" ]; then
		# snapshot mode stamps the local worktree HEAD: the snapshot archive
		# was built from exactly that tree
		COMMIT="$(git -C "$ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"
		sed -i "s/^_commit=.*/_commit='$COMMIT'/" "$WORKDIR/PKGBUILD"
		sed -i "s/^_buildtime=.*/_buildtime='$(date -u +%Y-%m-%dT%H:%M:%SZ)'/" "$WORKDIR/PKGBUILD"
		ARCHIVE="$({ find "$ROOT/dist" -maxdepth 1 -type f -name 'nenya-*.tar.gz' -printf '%T@ %p\n' 2>/dev/null || true; } | sort -rn | head -n1 | cut -d' ' -f2-)"
		if [ -z "$ARCHIVE" ]; then
			fail "no goreleaser snapshot source archive under dist/ (run: goreleaser release --snapshot --clean --skip=publish,before,sign)"
		fi
		VER="$(basename "$ARCHIVE" .tar.gz)"
		VER="${VER#nenya-}"
		# hyphens are invalid in pkgver; the release-equivalent simulation
		# renames the archive and its top-level dir to the sanitized version
		SNAP="${VER//-/_}"
		STAGE="$TMP/repack"
		mkdir -p "$STAGE"
		tar -xzf "$ARCHIVE" -C "$STAGE" || fail "cannot extract snapshot archive: $ARCHIVE"
		if [ "$SNAP" != "$VER" ]; then
			mv "$STAGE/nenya-$VER" "$STAGE/nenya-$SNAP" || fail "cannot rename the snapshot top-level dir"
		fi
		tar -C "$STAGE" -czf "$WORKDIR/nenya-$SNAP.tar.gz" "nenya-$SNAP" || fail "cannot repack the simulated release archive"
		# bare-filename source: deterministic, no URL lookup involved
		sed -i "s/^source=.*/source=(\"nenya-$SNAP.tar.gz\")/" "$WORKDIR/PKGBUILD"
		SHA="$(sha256sum "$WORKDIR/nenya-$SNAP.tar.gz" | cut -d' ' -f1)" || fail "cannot hash the repacked archive"
		sed -i "s/^sha256sums=.*/sha256sums=('$SHA')/" "$WORKDIR/PKGBUILD"
		sed -i "s/^pkgver=.*/pkgver=$SNAP/" "$WORKDIR/PKGBUILD"
		EXPECTED_VER="$SNAP"
		ok "snapshot archive simulated as release: nenya-$SNAP.tar.gz (from $(basename "$ARCHIVE"))"
	else
		EXPECTED_VER="$(sed -n 's/^pkgver=//p' "$WORKDIR/PKGBUILD" | head -n1)"
		ok "release mode: committed pkgver/sha256sums/provenance used as-is; makepkg downloads the asset and enforces checksums"
	fi
else
	cp "$PKGDIR/PKGBUILD" "$WORKDIR/"
fi

# --- build (--check exercises the PKGBUILD check() = go test ./...) ---------

# hermetic against the user's makepkg.conf: PKGDEST/PKGEXT/BUILDDIR are
# pinned so the package lands in WORKDIR with a known extension and src/
# stays where later assertions expect it
(cd "$WORKDIR" && PKGDEST="$WORKDIR" PKGEXT='.pkg.tar.zst' BUILDDIR="$WORKDIR" makepkg -f --check) >"$TMP/makepkg.log" 2>&1 ||
	{
		echo "check.sh: makepkg log (last 80 lines):" >&2
		tail -n 80 "$TMP/makepkg.log" >&2
		fail "makepkg failed (log is temporary; re-run to reproduce)"
	}
ok "makepkg build+check succeeded (check() = go test ./...)"

PKGTAR="$(find "$WORKDIR" -maxdepth 1 -type f -name "$PKG-*.pkg.tar.zst" -printf '%T@ %p\n' | sort -rn | head -n1 | cut -d' ' -f2-)"
if [ -z "$PKGTAR" ]; then
	fail "no built package under $WORKDIR"
fi

# --- assertions over the built package ---------------------------------------

# exact file list: metadata members (dotfiles) and directories excluded,
# everything else must match the shipped set byte for byte
EXPECTED_FILES="etc/nenya/config.json.example
usr/bin/nenya
usr/lib/systemd/system/nenya.service
usr/lib/systemd/system/nenya.socket
usr/share/licenses/$PKG/LICENSE"
pacman -Qlp "$PKGTAR" >"$TMP/pkgfiles.txt" || fail "pacman -Qlp failed on $PKGTAR"
ACTUAL_FILES="$(cut -d' ' -f2- "$TMP/pkgfiles.txt" | sed 's#^/##' | { grep -v '/$' || true; } | { grep -v '^\.' || true; } | sort -u)"
if [ "$ACTUAL_FILES" != "$EXPECTED_FILES" ]; then
	diff -u <(echo "$EXPECTED_FILES") <(echo "$ACTUAL_FILES") >&2 || true
	fail "package file list mismatch"
fi
ok "package file list is exact"

# the shipped binary must report the version it was built with
EXTRACT="$TMP/extract"
mkdir -p "$EXTRACT"
tar --zstd -xf "$PKGTAR" -C "$EXTRACT" || fail "cannot extract the built package: $PKGTAR"
if [ "$PKG" = "nenya-git" ]; then
	# the formula must mirror the nenya-git PKGBUILD's pkgver() (this package
	# pins it); guarded so a failed describe fails loudly here
	EXPECTED_VER="$(git -C "$WORKDIR/src/nenya" describe --tags --long 2>/dev/null | sed 's/^v//;s/-/.r/;s/-/./g' || true)"
	if [ -z "$EXPECTED_VER" ]; then
		fail "cannot derive the expected version from $WORKDIR/src/nenya (git describe failed)"
	fi
fi
GOT_VER="$("$EXTRACT/usr/bin/nenya" version)" || fail "cannot query the installed binary's version"
if [ "$GOT_VER" != "$EXPECTED_VER" ]; then
	fail "version mismatch: binary reports '$GOT_VER', expected '$EXPECTED_VER'"
fi
ok "binary version output matches pkgver ($EXPECTED_VER)"

# the VCS package self-stamps provenance from the clone; the version --json
# surface (keys pinned by cmd/nenya/main_test.go) carries commit/build_time
if [ "$PKG" = "nenya-git" ]; then
	EXPECTED_COMMIT="$(git -C "$WORKDIR/src/nenya" rev-parse HEAD)" || fail "cannot read the clone's HEAD commit"
	EXPECTED_BT="$(git -C "$WORKDIR/src/nenya" log -1 --format=%cI)" || fail "cannot read the clone's commit date"
	GOT_JSON="$("$EXTRACT/usr/bin/nenya" version --json)" || fail "cannot query the installed binary's version --json"
	# compact json.Marshal output; substring probes, no jq dependency
	if ! echo "$GOT_JSON" | grep -qF "\"commit\":\"$EXPECTED_COMMIT\""; then
		fail "stamped commit mismatch: expected $EXPECTED_COMMIT, got $GOT_JSON"
	fi
	if ! echo "$GOT_JSON" | grep -qF "\"build_time\":\"$EXPECTED_BT\""; then
		fail "stamped build time mismatch: expected $EXPECTED_BT, got $GOT_JSON"
	fi
	ok "binary commit/build_time match the clone (self-stamped)"
fi

# --- optional namcap ----------------------------------------------------------

if command -v namcap >/dev/null 2>&1; then
	set +e
	namcap "$WORKDIR/PKGBUILD" >"$TMP/namcap.log" 2>&1
	NAMCAP_RC=$?
	set -e
	if [ "$NAMCAP_RC" -ne 0 ]; then
		cat "$TMP/namcap.log" >&2
		fail "namcap exited unexpectedly (rc=$NAMCAP_RC)"
	fi
	if grep -qE ' E: ' "$TMP/namcap.log"; then
		cat "$TMP/namcap.log" >&2
		fail "namcap reported errors"
	fi
	ok "namcap reported no errors"
else
	echo "check.sh: note namcap not installed; lint skipped here (run it in CI/container)" >&2
fi

if [ "$PKG" = "nenya" ]; then
	echo "check.sh: PASS $PKG ($MODE mode)"
else
	echo "check.sh: PASS $PKG"
fi
