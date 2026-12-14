#!/usr/bin/env bash
# Dry-run fixture tests for packaging/aur/publish.sh (NENYA-446 pinning test).
#
# Builds a fully offline fixture (bare AUR repos, a fake release dir with a
# dummy source archive + checksums.txt, and a disposable copy of the
# packaging tree as a git repo tagged v0.22.0) and exercises publish.sh
# against it:
#   T1  dry-run first publish   — reports the exact bump and the prepared
#                                 commit; the packaging tree is untouched;
#                                 nothing pushed
#   T2  real publish            — default packages + version resolved from
#                                 git describe; both packages pushed; a
#                                 second identical run is an idempotent no-op
#   T3  re-tag (same version,   — pkgrel+1
#       new checksums)
#   T4  checksum mismatch       — fail closed: no rewrite, no push
#   T5  nenya-git dry-run       — SKIP kept (VCS convention), nothing
#                                 pushed, tree untouched
#   T6  AUR_KEY ssh branch      — a stub ssh on PATH captures the composed
#                                 GIT_SSH_COMMAND (-i, IdentitiesOnly, pinned
#                                 known_hosts) and the key value is never
#                                 logged
#
# The tests never touch the real packaging/aur tree (publish.sh operates on
# the fixture copy via --pkg-root) and never touch the network; every git
# write lands in the fixture HOME.
set -euo pipefail

fail() {
	echo "test-publish.sh: FAIL $*" >&2
	exit 1
}
ok() {
	echo "test-publish.sh: ok   $*"
}

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PUBLISH="$ROOT/packaging/aur/publish.sh"

if [ ! -x "$PUBLISH" ]; then
	fail "packaging/aur/publish.sh missing or not executable (write it to make this pin pass)"
fi

FIXROOT="$(mktemp -d)"
trap 'rm -rf "$FIXROOT"' EXIT

VER="0.22.0"

# make_fixture <dir>: bare AUR repos, a fake release dir, a git-tagged copy
# of the packaging tree, and an isolated HOME with a git identity.
make_fixture() {
	local fix="$1"
	mkdir -p "$fix/aur" "$fix/release" "$fix/home"
	# isolated HOME: stable git identity for the publisher's commits, and
	# immune to the user's real config (notably commit.gpgsign) — publishing
	# in the fixture must not depend on local keys. Also keeps the test from
	# ever writing to the user's own ~/.gitconfig.
	export HOME="$fix/home"
	git config --global user.name "AUR Fixture"
	git config --global user.email "fixture@invalid"
	git config --global init.defaultBranch master
	git config --global commit.gpgsign false
	# bare AUR repositories (empty: first publish)
	git init -q --bare -b master "$fix/aur/nenya.git"
	git init -q --bare -b master "$fix/aur/nenya-git.git"
	# disposable copy of the packaging tree, committed and tagged like the
	# real repository at the release tag
	mkdir -p "$fix/pkgroot"
	cp -r "$ROOT/packaging" "$fix/pkgroot/packaging"
	git -C "$fix/pkgroot" init -q -b master
	git -C "$fix/pkgroot" add packaging
	git -C "$fix/pkgroot" commit -q -m "init"
	git -C "$fix/pkgroot" tag "v$VER"
}

# make_release <dir> <content-suffix>: a dummy source archive plus a
# goreleaser-style checksums.txt that correctly covers it
make_release() {
	local dir="$1" suffix="$2"
	echo "dummy source archive $suffix" >"$dir/blob"
	tar -czf "$dir/nenya-$VER.tar.gz" -C "$dir" blob
	rm -f "$dir/blob"
	# goreleaser-style: bare filename in the second column
	(cd "$dir" && sha256sum "nenya-$VER.tar.gz") >"$dir/checksums.txt"
}

run_publish() {
	local fix="$1"
	shift
	if ! "$PUBLISH" --aur-root "$fix/aur" --source-dir "$fix/release" --pkg-root "$fix/pkgroot" "$@" >"$fix/publish.log" 2>&1; then
		echo "publish.sh log (fixture $fix):" >&2
		cat "$fix/publish.log" >&2 || true
		fail "publish.sh exited non-zero"
	fi
}

expect_fail_publish() {
	local fix="$1"
	shift
	if "$PUBLISH" --aur-root "$fix/aur" --source-dir "$fix/release" --pkg-root "$fix/pkgroot" "$@" >"$fix/publish.log" 2>&1; then
		fail "publish.sh exited 0 but was expected to fail"
	fi
	echo "publish.sh log (fixture $fix, expected failure):" >&2
	cat "$fix/publish.log" >&2 || true
}

expect_grep() {
	local file="$1" pattern="$2" desc="$3"
	if ! grep -qE "$pattern" "$file"; then
		echo "--- $file ---" >&2
		cat "$file" >&2
		fail "$desc"
	fi
}

expect_absent() {
	local file="$1" pattern="$2" desc="$3"
	if grep -qE "$pattern" "$file"; then
		echo "--- $file ---" >&2
		cat "$file" >&2
		fail "$desc"
	fi
}

expect_refs() {
	local repo="$1" want="$2" desc="$3"
	local got
	got="$(git -C "$repo" for-each-ref --format='%(refname)' | wc -l)"
	if [ "$got" -ne "$want" ]; then
		git -C "$repo" for-each-ref >&2 || true
		fail "$desc (expected $want refs, got $got)"
	fi
}

# --- T1: dry-run first publish ------------------------------------------------

FIX="$FIXROOT/t1"
make_fixture "$FIX"
make_release "$FIX/release" "t1"
run_publish "$FIX" --dry-run --version "v$VER" --packages nenya

PKG="$FIX/pkgroot/packaging/aur/nenya/PKGBUILD"
SHA="$(cut -d' ' -f1 "$FIX/release/checksums.txt")"
COMMIT="$(git -C "$FIX/pkgroot" rev-list -n1 "v$VER")"

expect_grep "$PKG" "^sha256sums=\\('SKIP'\\)$" "T1: dry-run mutated the packaging tree"
expect_grep "$PKG" "^pkgrel=1$" "T1: dry-run mutated the packaging tree (pkgrel)"
expect_grep "$PKG" "^_commit='set-by-publisher'$" "T1: dry-run mutated the packaging tree (_commit)"
expect_grep "$FIX/pkgroot/packaging/aur/nenya/.SRCINFO" "^[[:space:]]*sha256sums = SKIP$" "T1: dry-run mutated the .SRCINFO"
ok "T1: packaging tree untouched by dry-run"

expect_grep "$FIX/publish.log" "would publish pkgver=$VER pkgrel=1 sha256=$SHA _commit=$COMMIT" "T1: exact bump not reported"
expect_grep "$FIX/publish.log" "prepared commit 'upgpkg: nenya $VER-1'" "T1: prepared commit not reported"
expect_grep "$FIX/publish.log" "DRY-RUN: no changes were pushed" "T1: dry-run summary missing"
expect_refs "$FIX/aur/nenya.git" 0 "T1: dry-run pushed to the bare repo"
ok "T1: bump + prepared commit reported, nothing pushed (dry-run)"

# --- T2: real publish (default packages, describe version) + idempotence -------

FIX="$FIXROOT/t2"
make_fixture "$FIX"
make_release "$FIX/release" "t2"
# no --version (git describe resolves the tag), no --packages (both default)
run_publish "$FIX"
SHA="$(cut -d' ' -f1 "$FIX/release/checksums.txt")"

expect_refs "$FIX/aur/nenya.git" 1 "T2: push did not create a nenya ref"
expect_refs "$FIX/aur/nenya-git.git" 1 "T2: push did not create a nenya-git ref"
expect_grep <(git -C "$FIX/aur/nenya.git" log -1 --format='%s') "upgpkg: nenya $VER-1" "T2: nenya commit message wrong"
expect_grep <(git -C "$FIX/aur/nenya-git.git" log -1 --format='%s') "upgpkg: nenya-git $VER-1" "T2: nenya-git commit message wrong"
expect_grep <(git -C "$FIX/aur/nenya.git" show HEAD:PKGBUILD) "^sha256sums=\\('$SHA'\\)$" "T2: pushed PKGBUILD lacks the rewritten checksum"
expect_grep "$FIX/pkgroot/packaging/aur/nenya/PKGBUILD" "^sha256sums=\\('$SHA'\\)$" "T2: pkg-root PKGBUILD not rewritten on a real run"
expect_grep "$FIX/pkgroot/packaging/aur/nenya/PKGBUILD" "^_commit='[0-9a-f]{40}'$" "T2: pkg-root _commit not the tag commit"
expect_absent "$FIX/pkgroot/packaging/aur/nenya/PKGBUILD" "SKIP" "T2: rewritten PKGBUILD still contains SKIP"
ok "T2: both packages pushed; pkg root rewritten on a real run"

BEFORE="$(git -C "$FIX/aur/nenya.git" rev-parse HEAD)"
run_publish "$FIX"
AFTER="$(git -C "$FIX/aur/nenya.git" rev-parse HEAD)"
if [ "$BEFORE" != "$AFTER" ]; then
	fail "T2: second identical run created a new commit (not idempotent)"
fi
expect_grep "$FIX/publish.log" "already up to date" "T2: idempotent rerun not reported as up to date"
ok "T2: second run is an idempotent no-op"

# --- T3: re-tag (same version, new checksums) → pkgrel+1 -----------------------

FIX="$FIXROOT/t3"
make_fixture "$FIX"
make_release "$FIX/release" "t3a"
run_publish "$FIX" --version "v$VER" --packages nenya
make_release "$FIX/release" "t3b"
run_publish "$FIX" --version "v$VER" --packages nenya
expect_grep "$FIX/pkgroot/packaging/aur/nenya/PKGBUILD" "^pkgrel=2$" "T3: pkgrel not bumped to 2 on re-tag"
expect_grep <(git -C "$FIX/aur/nenya.git" log -1 --format='%s') "upgpkg: nenya $VER-2" "T3: re-tag commit message wrong"
ok "T3: same version with new checksums bumps pkgrel to 2"

# --- T4: checksum mismatch fails closed ----------------------------------------

FIX="$FIXROOT/t4"
make_fixture "$FIX"
make_release "$FIX/release" "t4"
printf '0000000000000000000000000000000000000000000000000000000000000000  nenya-%s.tar.gz\n' "$VER" >"$FIX/release/checksums.txt"
expect_fail_publish "$FIX" --version "v$VER" --packages nenya
expect_grep "$FIX/pkgroot/packaging/aur/nenya/PKGBUILD" "^sha256sums=\\('SKIP'\\)$" "T4: PKGBUILD was rewritten despite the mismatch"
expect_refs "$FIX/aur/nenya.git" 0 "T4: something was pushed despite the mismatch"
ok "T4: mismatch fails closed (no rewrite, no push)"

# --- T5: nenya-git dry-run ------------------------------------------------------

FIX="$FIXROOT/t5"
make_fixture "$FIX"
make_release "$FIX/release" "t5"
run_publish "$FIX" --dry-run --version "v$VER" --packages nenya-git

PKG_GIT="$FIX/pkgroot/packaging/aur/nenya-git/PKGBUILD"
expect_grep "$PKG_GIT" "^sha256sums=\\('SKIP'\\)$" "T5: nenya-git checksums must stay SKIP (VCS convention)"
expect_grep "$FIX/publish.log" "would publish pkgver=$VER pkgrel=1 \\(VCS: version derived at build time\\)" "T5: nenya-git bump not reported"
expect_grep "$FIX/publish.log" "prepared commit 'upgpkg: nenya-git $VER-1'" "T5: nenya-git prepared commit not reported"
expect_refs "$FIX/aur/nenya-git.git" 0 "T5: dry-run pushed to the bare repo"
ok "T5: nenya-git bump reported, SKIP kept, nothing pushed (dry-run)"

# --- T6: AUR_KEY ssh branch ------------------------------------------------------

FIX="$FIXROOT/t6"
make_fixture "$FIX"
make_release "$FIX/release" "t6"
CAPTURE="$FIX/capture.txt"
mkdir -p "$FIX/bin"
cat >"$FIX/bin/ssh" <<STUB
#!/usr/bin/env bash
printf 'argv: %s\n' "\$*" >>'$CAPTURE'
printf 'sshcmd: %s\n' "\${GIT_SSH_COMMAND:-}" >>'$CAPTURE'
exit 0
STUB
chmod +x "$FIX/bin/ssh"

KEY="test-secret-key-material-never-log"
# the stub exits 0 without speaking the git protocol, so the clone fails —
# expected; the test only pins how GIT_SSH_COMMAND was composed and that the
# key value never reaches the log
if env PATH="$FIX/bin:$PATH" AUR_KEY="$KEY" \
	"$PUBLISH" --aur-root "ssh://aur@aur.archlinux.org" --source-dir "$FIX/release" \
	--pkg-root "$FIX/pkgroot" --dry-run --version "v$VER" --packages nenya \
	>"$FIX/publish.log" 2>&1; then
	fail "T6: publish.sh exited 0 against a non-git ssh stub (expected clone failure)"
fi
expect_grep "$CAPTURE" "aur\\.archlinux\\.org" "T6: ssh stub was not invoked with the AUR host"
expect_grep "$CAPTURE" " -i /.*aur_key " "T6: GIT_SSH_COMMAND lacks the AUR key identity file"
expect_grep "$CAPTURE" "IdentitiesOnly=yes" "T6: GIT_SSH_COMMAND lacks IdentitiesOnly"
expect_grep "$CAPTURE" "UserKnownHostsFile=$ROOT/packaging/aur/aur_known_hosts" "T6: GIT_SSH_COMMAND lacks the pinned known_hosts"
expect_grep "$CAPTURE" "StrictHostKeyChecking=yes" "T6: GIT_SSH_COMMAND lacks StrictHostKeyChecking"
expect_grep "$FIX/publish.log" "using AUR_KEY from the environment" "T6: AUR_KEY usage not reported"
expect_grep "$FIX/publish.log" "cannot clone" "T6: clone failure not surfaced"
expect_absent "$FIX/publish.log" "$KEY" "T6: key material leaked to the log"
expect_absent "$FIX/publish.log" "aur_key" "T6: key path leaked to the log"
expect_grep "$FIX/pkgroot/packaging/aur/nenya/PKGBUILD" "^sha256sums=\\('SKIP'\\)$" "T6: failed run mutated the packaging tree"
ok "T6: GIT_SSH_COMMAND pinned correctly (-i, IdentitiesOnly, known_hosts); key value/path never logged"

echo "test-publish.sh: PASS (6 scenarios)"
