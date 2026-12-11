#!/bin/sh
# Cross-version journal stand; README.md next to this file says what it proves.
# Everything it writes stays under one root that this run creates and names
# first, and only that root is ever removed; run_test.py checks the refusals.
set -eu

fail() {
	echo "xversion: $*" >&2
	exit 1
}

repo=$(cd "$(dirname "$0")/../.." && pwd -P)

# The old side is the public 0.2.2-preview release, by tag or by its commit. A
# private clone without them may use the commit the release was exported from,
# only while the code the stand compiles is the same tree, object for object.
release=v0.2.2-preview
release_commit=0b78fa355bc9e8a9f180cd1caafde18bcf65bfba
export_source=a106edd531803f2a61d8df171ff17ba9ea8500aa
release_trees="59e72a9f3f1f7f0afa8b4a35dee7b6735f6b525d c75577c44709ff8ac4739fbf7f568f7f046acd25 015cd819e5fbcf25c5d2bef29ef303bff817dda6 eb4281f4ba515608895c849eb24da9cf92460db0"
commit() { git -C "$repo" rev-parse -q --verify "$1^{commit}" 2>/dev/null; }
release_code() {
	trees=$(git -C "$repo" rev-parse "$1:cmd" "$1:internal" "$1:go.mod" "$1:go.sum" 2>/dev/null) || return 1
	[ "$(echo $trees)" = "$release_trees" ]
}
if [ -n "${PT_XVERSION_OLD:-}" ]; then
	old=$(commit "$PT_XVERSION_OLD") || fail "no commit $PT_XVERSION_OLD in $repo"
	old_name=$PT_XVERSION_OLD
elif tagged=$(commit "$release"); then
	[ "$tagged" = "$release_commit" ] || fail "$release is $tagged here, not the published $release_commit"
	old=$tagged old_name=$release
elif old=$(commit "$release_commit"); then
	old_name=$release
elif old=$(commit "$export_source") && release_code "$old"; then
	old_name="$release (its export source)"
else
	fail "$release ($release_commit) is not in this clone; fetch the tag first"
fi
new_name="working tree at $(git -C "$repo" rev-parse HEAD)"
[ -z "$(git -C "$repo" status --porcelain --untracked-files=no)" ] || new_name="$new_name with uncommitted changes"

# mktemp's own status decides; nothing is written before its directory is
# confirmed fresh, empty and right under the temporary parent, and it carries
# this run's token so that the cleanup removes it and nothing else.
parent=$(cd "${TMPDIR:-/tmp}" && pwd -P) || fail "no temporary directory"
case "$parent" in /* ) ;; *) fail "unusable temporary directory: $parent" ;; esac
[ "$parent" != / ] || fail "the temporary directory is /"
made=$(mktemp -d "$parent/ptxversion.XXXXXX") || fail "mktemp failed; nothing was written"
case "$made" in "$parent"/ptxversion.??????) ;; *) fail "mktemp gave $made, not a new directory under $parent" ;; esac
[ -d "$made" ] && [ ! -L "$made" ] || fail "mktemp gave $made, which is no directory"
[ -z "$(ls -A "$made")" ] || fail "mktemp gave $made, which is not empty"
root=$made
token=$(od -An -tx1 -N16 /dev/urandom | tr -d ' \n')
printf '%s\n' "$token" >"$root/.xversion-run"

remove_root() {
	case "$root" in "$parent"/ptxversion.??????) ;; *) fail "refusing to remove $root" ;; esac
	[ -d "$root" ] && [ ! -L "$root" ] && [ "$(cat "$root/.xversion-run")" = "$token" ] ||
		fail "refusing to remove $root: this run did not make it"
	rm -rf "$root"
}

inside() {
	case "$1" in "$root"/*) return 0 ;; esac
	fail "refusing $1, outside $root"
}

go=$(cd "$repo" && go env GOROOT)/bin/go
gocache=$("$go" env GOCACHE)
gomodcache=$("$go" env GOMODCACHE)
home=$root/home tmp=$root/tmp xdg=$root/xdg tree=$root/old
for path in "$home" "$tmp" "$xdg/config" "$xdg/data" "$xdg/state" "$xdg/cache" "$xdg/run" "$tree"; do
	inside "$path"
	mkdir -p "$path"
done
chmod 700 "$xdg/run"
echo "xversion root: $root"
echo "xversion HOME=$home TMPDIR=$tmp XDG_*=$xdg/*"
echo "xversion old tree: $tree, $old_name = $old"
echo "xversion new tree: $repo, read only"
echo "xversion toolchain caches, build only: $gocache $gomodcache"

git -C "$repo" archive "$old" | tar -x -C "$tree"
# The only change to the old code is the test clock seam main added later, so
# a phase can stand past an invitation; unset, it reads the real clock.
daemon=$tree/internal/daemon
line='func unixNow() int64                             { return time.Now().Unix() }'
[ "$(grep -cxF "$line" "$daemon/daemon.go")" = 1 ] || fail "unexpected old daemon.go"
grep -vxF "$line" "$daemon/daemon.go" >"$tmp/daemon.go"
mv "$tmp/daemon.go" "$daemon/daemon.go"
cp "$repo/internal/daemon/clock.go" "$repo/internal/daemon/xversion_test.go" "$repo/internal/daemon/xversion_scenarios_test.go" \
	"$repo/internal/daemon/xversion_held_test.go" "$daemon/"

# PT_XVERSION_NEW=<revision> checks that revision instead of this working tree,
# to see the stand fail where a version regresses.
new=$repo
if [ -n "${PT_XVERSION_NEW:-}" ]; then
	revision=$(commit "$PT_XVERSION_NEW") || fail "no commit $PT_XVERSION_NEW in $repo"
	new=$root/new new_name="$PT_XVERSION_NEW = $revision"
	inside "$new"
	mkdir -p "$new"
	git -C "$repo" archive "$revision" | tar -x -C "$new"
	cp "$repo/internal/daemon/xversion_test.go" "$repo/internal/daemon/xversion_scenarios_test.go" \
		"$repo/internal/daemon/xversion_held_test.go" "$new/internal/daemon/"
	echo "xversion new tree replaced by $new, $new_name"
fi

# run TREE PHASE SCENARIO: one phase in a clean environment pointing inside the root.
run() {
	echo "xversion: $3 $2 in $1"
	(cd "$1" && env -i PATH="$PATH" HOME="$home" TMPDIR="$tmp" \
		XDG_CONFIG_HOME="$xdg/config" XDG_DATA_HOME="$xdg/data" XDG_STATE_HOME="$xdg/state" \
		XDG_CACHE_HOME="$xdg/cache" XDG_RUNTIME_DIR="$xdg/run" \
		GOCACHE="$gocache" GOMODCACHE="$gomodcache" GOTOOLCHAIN=local GOPROXY=off GOFLAGS=-mod=readonly \
		PEERTURN_NO_UPDATE_CHECK=1 PT_XVERSION_ROOT="$root" PT_XVERSION_PHASE="$2" PT_XVERSION_SCENARIO="$3" \
		"$go" test -tags xversion -count=1 -v -run '^TestXVersion$' ./internal/daemon)
}

failed=""
for scenario in answer_receipt_lost hello_receipt_lost join_waits_past_expiry permit_receipt_lost \
	held_kept_through_downgrade held_revoked_on_downgrade; do
	if run "$tree" build "$scenario" && run "$new" check1 "$scenario" &&
		run "$tree" check2 "$scenario" && run "$new" check3 "$scenario"; then
		continue
	fi
	failed="$failed $scenario"
done
echo "xversion: old = $old_name = $old"
echo "xversion: new = $new_name"
if [ -n "$failed" ]; then
	fail "failed:$failed; the root stays for inspection: $root"
fi
echo "xversion: every scenario passed old -> new -> old -> new"
remove_root
