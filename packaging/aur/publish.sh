#!/usr/bin/env bash
# AUR publisher for the nenya source packages (NENYA-446).
#
# Idempotent: bumps and checksums the nenya PKGBUILD from a release,
# regenerates .SRCINFO, and pushes both packages to their AUR git repos.
#
# Usage:
#   publish.sh [--dry-run] [--version vX.Y.Z] [--packages nenya,nenya-git]
#              [--aur-root URL-or-path] [--source-dir DIR]
#              [--checksums FILE] [--pkg-root DIR]
#
#   --dry-run       do everything except the push AND except touching the
#                   packaging tree: rewrites happen on a temp copy, the
#                   prepared commits and the exact bump are reported
#   --version       release tag (vX.Y.Z); default: git describe --tags
#                   --abbrev=0 in the pkg root
#   --packages      comma-separated subset (default: nenya,nenya-git)
#   --aur-root      AUR git root; default ssh://aur@aur.archlinux.org
#                   (cloned as <aur-root>/<pkg>.git; a filesystem path works
#                   for fixtures)
#   --source-dir    directory holding nenya-<version>.tar.gz and
#                   checksums.txt instead of downloading them from the
#                   GitHub release (fixture/CI seam)
#   --checksums     checksums.txt override (default: <source-dir>/checksums.txt
#                   or the release asset)
#   --pkg-root      repository root owning packaging/aur (default: this
#                   script's repo root; test seam)
#
# Safety: the release archive's sha256 is verified against checksums.txt and
# a mismatch fails closed before anything is rewritten or pushed; every
# rewrite is validated on a temp copy (SKIP guard anchored to sha256sums,
# .SRCINFO regenerated) before it is installed into the packaging tree; the
# nenya PKGBUILD is refused if any checksum is still SKIP after the rewrite.
# A real run leaves the rewritten PKGBUILD/.SRCINFO in the packaging tree
# for the operator to commit (revert with git checkout packaging/aur/<pkg>
# if unwanted). SSH pushes use a pinned known_hosts entry for
# aur.archlinux.org and never log key material or key paths.
set -euo pipefail

fail() {
	echo "publish.sh: FAIL $*" >&2
	exit 1
}
log() {
	echo "publish: $*"
}

DRY_RUN=0
VERSION=""
PKGS="nenya,nenya-git"
AUR_ROOT="ssh://aur@aur.archlinux.org"
SOURCE_DIR=""
CHECKSUMS=""
PKG_ROOT=""

while [ "$#" -gt 0 ]; do
	case "$1" in
	--dry-run) DRY_RUN=1 ;;
	--version)
		[ "$#" -ge 2 ] || fail "--version requires a value"
		VERSION="$2"
		shift
		;;
	--packages)
		[ "$#" -ge 2 ] || fail "--packages requires a value"
		PKGS="$2"
		shift
		;;
	--aur-root)
		[ "$#" -ge 2 ] || fail "--aur-root requires a value"
		AUR_ROOT="$2"
		shift
		;;
	--source-dir)
		[ "$#" -ge 2 ] || fail "--source-dir requires a value"
		SOURCE_DIR="$2"
		shift
		;;
	--checksums)
		[ "$#" -ge 2 ] || fail "--checksums requires a value"
		CHECKSUMS="$2"
		shift
		;;
	--pkg-root)
		[ "$#" -ge 2 ] || fail "--pkg-root requires a value"
		PKG_ROOT="$2"
		shift
		;;
	*)
		fail "unknown option: '$1' (see the header for the interface)"
		;;
	esac
	shift
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [ -z "$PKG_ROOT" ]; then
	PKG_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
fi

# preflight: surface missing tooling with a clear message instead of a
# cryptic abort mid-publish
for tool in git makepkg awk sha256sum; do
	command -v "$tool" >/dev/null 2>&1 || fail "required tool not found in PATH: $tool"
done
for cfg in user.name user.email; do
	if [ -z "$(git -C "$PKG_ROOT" config "$cfg" 2>/dev/null || true)" ]; then
		fail "git identity incomplete: $cfg is not configured; the AUR commits need it"
	fi
done

# --- version resolution -------------------------------------------------------

if [ -z "$VERSION" ]; then
	VERSION="$(git -C "$PKG_ROOT" describe --tags --abbrev=0)" ||
		fail "cannot resolve the release version (pass --version)"
fi
case "$VERSION" in
v*) VER="${VERSION#v}" ;;
*) VER="$VERSION" ;;
esac
if [ -z "$VER" ]; then
	fail "invalid version: empty after normalization ('$VERSION')"
fi
case "$VER" in
*[!0-9.]*) fail "invalid version: '$VER' (pkgver allows digits and dots only)" ;;
esac
log "publishing version $VER"

# --- ssh setup (only for ssh-style AUR roots) ----------------------------------

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

case "$AUR_ROOT" in
ssh://* | *aur.archlinux.org*)
	KNOWN_HOSTS="$SCRIPT_DIR/aur_known_hosts"
	if [ ! -r "$KNOWN_HOSTS" ]; then
		fail "$KNOWN_HOSTS missing; it pins the aur.archlinux.org host key"
	fi
	SSH_OPTS="-o UserKnownHostsFile=$KNOWN_HOSTS -o StrictHostKeyChecking=yes"
	if [ -n "${AUR_KEY:-}" ]; then
		# the key material and its path are never logged
		old_umask="$(umask)"
		umask 077
		printf '%s\n' "$AUR_KEY" >"$TMP/aur_key"
		umask "$old_umask"
		SSH_OPTS="$SSH_OPTS -i $TMP/aur_key -o IdentitiesOnly=yes"
		log "using AUR_KEY from the environment (IdentitiesOnly)"
	else
		log "using the local ssh agent"
	fi
	export GIT_SSH_COMMAND="ssh $SSH_OPTS"
	;;
esac

# --- nenya release artifacts ----------------------------------------------------

# membership, not substring: nenya must be selected as its own element
NEED_RELEASE=0
case ",$PKGS," in
*,nenya,*) NEED_RELEASE=1 ;;
esac

# verify_release <archive> <checksums>: the archive's sha256 must appear in
# checksums.txt for its basename; fail closed on any mismatch or absence
verify_release() {
	local archive="$1" sums="$2"
	local name expect actual
	name="$(basename "$archive")"
	expect="$(awk -v n="$name" '$2 == n { print $1; exit }' "$sums")"
	if [ -z "$expect" ]; then
		fail "checksums.txt has no entry for $name"
	fi
	actual="$(sha256sum "$archive" | cut -d' ' -f1)"
	if [ "$actual" != "$expect" ]; then
		fail "sha256 mismatch for $name: expected $expect, got $actual"
	fi
	log "verified $name against checksums.txt ($actual)"
}

archive="$TMP/nenya-$VER.tar.gz"
SHA=""
COMMIT=""
BUILDTIME=""
if [ "$NEED_RELEASE" -eq 1 ]; then
	if [ -n "$SOURCE_DIR" ]; then
		archive="$SOURCE_DIR/nenya-$VER.tar.gz"
		[ -f "$archive" ] || fail "source archive missing: $archive"
		sums_file="${CHECKSUMS:-$SOURCE_DIR/checksums.txt}"
	else
		command -v curl >/dev/null 2>&1 ||
			fail "curl is required to download the release (or pass --source-dir)"
		base="https://github.com/gumieri/nenya/releases/download/v$VER"
		log "downloading $base/nenya-$VER.tar.gz"
		curl -fsSL --retry 3 -o "$archive" "$base/nenya-$VER.tar.gz" ||
			fail "cannot download the release archive (does v$VER ship one?)"
		sums_file="${CHECKSUMS:-$TMP/checksums.txt}"
		if [ -z "$CHECKSUMS" ]; then
			log "downloading $base/checksums.txt"
			curl -fsSL --retry 3 -o "$sums_file" "$base/checksums.txt" ||
				fail "cannot download checksums.txt"
		fi
	fi
	[ -f "$sums_file" ] || fail "checksums file missing: $sums_file"
	verify_release "$archive" "$sums_file"
	SHA="$(sha256sum "$archive" | cut -d' ' -f1)"
	COMMIT="$(git -C "$PKG_ROOT" rev-list -n1 "v$VER")" ||
		fail "cannot resolve the release tag v$VER in $PKG_ROOT"
	[ -n "$COMMIT" ] || fail "release tag v$VER not found in $PKG_ROOT"
	BUILDTIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
fi

# --- per-package publish ---------------------------------------------------------

# pkg_state <clone-pkgbuild> <field>: read pkgver/pkgrel
pkg_state() {
	sed -n "s/^$1=//p" "$2" | head -n1
}

# aur_sha <clone-pkgbuild>: the checksum from the AUR PKGBUILD with the
# sha256sums array wrapper stripped: ('<sha>') -> <sha>
aur_sha() {
	sed -n "s/^sha256sums=('\([^']*\)').*/\1/p" "$1" | head -n1
}

publish_one() {
	local pkg="$1"
	local pkgdir="$PKG_ROOT/packaging/aur/$pkg"
	local clone="$TMP/aur-$pkg"
	local work="$TMP/work-$pkg"
	local rel=1 skip=0 BUMP

	[ -f "$pkgdir/PKGBUILD" ] || fail "$pkgdir/PKGBUILD missing"
	[ -f "$pkgdir/.SRCINFO" ] || fail "$pkgdir/.SRCINFO missing"

	log "cloning $AUR_ROOT/$pkg.git"
	if ! git clone -q "$AUR_ROOT/$pkg.git" "$clone" 2>"$TMP/clone-err"; then
		cat "$TMP/clone-err" >&2 || true
		fail "cannot clone $AUR_ROOT/$pkg.git"
	fi

	# pkgrel rule: same pkgver + same checksums on the AUR -> skip; same
	# pkgver with different checksums (re-tag) -> pkgrel+1; new pkgver -> 1
	if [ -f "$clone/PKGBUILD" ]; then
		aur_ver="$(pkg_state pkgver "$clone/PKGBUILD")"
		if [ "$aur_ver" = "$VER" ]; then
			if [ "$pkg" = "nenya" ]; then
				if [ "$(aur_sha "$clone/PKGBUILD")" = "$SHA" ]; then
					skip=1
				else
					rel="$(($(pkg_state pkgrel "$clone/PKGBUILD") + 1))"
				fi
			else
				skip=1
			fi
		fi
	fi

	if [ "$skip" -eq 1 ]; then
		log "$pkg already up to date; skipping"
		return 0
	fi

	# all rewrites happen on a temp copy; the packaging tree is touched only
	# when a real run installs the validated result
	local pkgb="$work/PKGBUILD"
	cp -r "$pkgdir" "$work"
	sed -i "s/^pkgver=.*/pkgver=$VER/" "$pkgb"
	sed -i "s/^pkgrel=.*/pkgrel=$rel/" "$pkgb"
	if [ "$pkg" = "nenya" ]; then
		sed -i "s/^sha256sums=.*/sha256sums=('$SHA')/" "$pkgb"
		sed -i "s/^_commit=.*/_commit='$COMMIT'/" "$pkgb"
		sed -i "s/^_buildtime=.*/_buildtime='$BUILDTIME'/" "$pkgb"
		if grep -qE '^sha256sums=.*SKIP' "$pkgb"; then
			fail "refusing to publish $pkg: a checksum is still SKIP after the rewrite"
		fi
	fi

	(cd "$work" && makepkg --printsrcinfo >.SRCINFO) ||
		fail "cannot regenerate $pkg/.SRCINFO"

	if [ "$pkg" = "nenya" ]; then
		BUMP="pkgver=$VER pkgrel=$rel sha256=$SHA _commit=$COMMIT"
	else
		BUMP="pkgver=$VER pkgrel=$rel (VCS: version derived at build time)"
	fi
	if [ "$DRY_RUN" -eq 1 ]; then
		log "$pkg would publish $BUMP"
		log "$pkg prepared commit 'upgpkg: $pkg $VER-$rel'"
		log "DRY-RUN: $pkg would be pushed"
		return 0
	fi
	log "$pkg bump: $BUMP"

	# real run: install the validated rewrite into the packaging tree and
	# the clone, then commit and push
	cp "$pkgb" "$pkgdir/PKGBUILD" || fail "cannot install $pkg/PKGBUILD (git checkout packaging/aur/$pkg reverts)"
	cp "$work/.SRCINFO" "$pkgdir/.SRCINFO" || fail "cannot install $pkg/.SRCINFO (git checkout packaging/aur/$pkg reverts)"
	cp "$pkgb" "$work/.SRCINFO" "$clone/"
	git -C "$clone" add PKGBUILD .SRCINFO
	if git -C "$clone" diff --cached --quiet; then
		log "$pkg: nothing changed after all; skipping"
		return 0
	fi
	git -C "$clone" commit -q -m "upgpkg: $pkg $VER-$rel" ||
		fail "cannot commit the AUR update for $pkg"
	log "$pkg committed 'upgpkg: $pkg $VER-$rel'"

	git -C "$clone" push -q origin HEAD ||
		fail "cannot push $pkg to $AUR_ROOT"
	log "$pkg pushed"
}

IFS=',' read -ra PKG_LIST <<<"$PKGS"
for pkg in "${PKG_LIST[@]}"; do
	case "$pkg" in
	nenya | nenya-git) ;;
	*) fail "unknown package: '$pkg' (expected nenya or nenya-git)" ;;
	esac
	publish_one "$pkg"
done

if [ "$DRY_RUN" -eq 1 ]; then
	log "DRY-RUN: no changes were pushed and the packaging tree is untouched"
fi
log "PASS ($VER)"
