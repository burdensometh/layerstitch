#!/bin/sh
set -eu
test "$#" -eq 1
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
binary=${LAYERSTITCH_BIN:-"$root/bin/layerstitch"}
fixture=${LAYERSTITCH_FIXTURE:-"$root/bin/layerstitch-fixture"}
test -x "$binary" && test -x "$fixture"
mkdir -m 700 -- "$1"
work=$(CDPATH= cd -- "$1" && pwd)
"$fixture" serve -ready-file "$work/registry.url" >"$work/registry.log" 2>&1 &
registry=$!
halt() { kill "$registry" 2>/dev/null || true; wait "$registry" 2>/dev/null || true; }
trap halt EXIT
attempt=0
until [ -s "$work/registry.url" ]; do
    attempt=$((attempt+1))
    test "$attempt" -lt 200 && kill -0 "$registry"
    sleep .05
done
url=$(cat "$work/registry.url")
fc() { "$binary" -store "$work/store" "$@"; }
json_field() {
    sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$2" | head -n 1
}
fc pull -registry "$url" -repository fixture -ref stable -tag stable -platform linux/amd64 >"$work/pull.json"
fc import -layout "$root/testdata/v1" -ref alias -tag alias -platform linux/amd64 >"$work/alias.json"
halt
trap - EXIT
fc unpack -tag stable >"$work/cold.json"
fc unpack -tag alias >"$work/warm.json"
grep -F '"built":2,"reused":0' "$work/cold.json"
grep -F '"built":0,"reused":2' "$work/warm.json"
fc view-open -tag stable -ttl 2m >"$work/open.json"
old=$(json_field rootPath "$work/open.json")
token=$(json_field token "$work/open.json")
test -n "$old" && test -n "$token"
test "$(cat "$old/app/value")" = new
test "$(cat "$old/app/arch")" = amd64
test "$(stat -c %a "$old/app/value")" = 755
test "$(stat -c %i "$old/app/value")" = "$(stat -c %i "$old/app/hard")"
test "$(readlink "$old/app/link")" = value
test ! -e "$old/app/remove" && test ! -e "$old/app/opaque/old"
test "$(cat "$old/app/opaque/new")" = keep
fc inspect -tag stable -deep >"$work/inspect.json"
grep -o '"verified":true' "$work/inspect.json"
fc chain -tag stable -deep >"$work/chain.json"
fc untag -tag alias >"$work/untag-alias.json"
fc import -layout "$root/testdata/v1" -ref arm64 -tag stable -platform linux/arm64/v8 >"$work/moved.json"
fc unpack -tag stable >"$work/arm.json"
fc prune -dry-run >"$work/prune-preview.json"
fc prune >"$work/prune-with-view.json"
fc view-get -token "$token" >"$work/held.json"
test "$(json_field rootPath "$work/held.json")" = "$old"
test "$(cat "$old/app/arch")" = amd64
fc view-close -token "$token" >"$work/close.json"
fc prune >"$work/reclaimed.json"
test ! -e "$old"
fc prune >"$work/reclaimed-again.json"
grep -o '"applied":\[\]' "$work/reclaimed-again.json"
# Staged promotion: prepare arm64 while the tag keeps serving the amd64 root.
fc import -layout "$root/testdata/v1" -ref amd64 -tag staged -platform linux/amd64 >"$work/staged-import.json"
fc unpack -tag staged >"$work/staged-unpack.json"
fc view-open -tag staged -ttl 2m >"$work/staged-open.json"
stagedOld=$(json_field rootPath "$work/staged-open.json")
stagedToken=$(json_field token "$work/staged-open.json")
test "$(cat "$stagedOld/app/arch")" = amd64
fc stage -layout "$root/testdata/v1" -ref arm64 -tag staged -platform linux/arm64/v8 >"$work/stage.json"
grep -o '"ready":false' "$work/stage.json"
# During image preparation and unpack the tag still resolves to the old root.
fc view-open -tag staged -ttl 2m >"$work/staged-mid.json"
test "$(json_field rootPath "$work/staged-mid.json")" = "$stagedOld"
fc stage-status -tag staged >"$work/stage-status-1.json"
grep -o '"ready":false' "$work/stage-status-1.json"
fc unpack-stage -tag staged >"$work/stage-unpack.json"
grep -o '"staged":true' "$work/stage-unpack.json"
fc stage-status -tag staged >"$work/stage-status-2.json"
grep -o '"ready":true' "$work/stage-status-2.json"
newChain=$(json_field chain "$work/stage-status-2.json")
# The new ChainID is openable before the tag generation changes.
fc view-open -chain "$newChain" -ttl 2m >"$work/staged-chain-view.json"
test "$(cat "$(json_field rootPath "$work/staged-chain-view.json")/app/arch")" = arm64
# Only one promotion from the observed old generation can succeed.
fc promote -tag staged >"$work/promote.json"
test "$(json_field chain "$work/promote.json")" = "$newChain"
if fc promote -tag staged >"$work/promote-again.json" 2>"$work/promote-again.err"; then
    echo "second promote must fail" >&2
    exit 1
fi
grep -qi conflict "$work/promote-again.err"
# Post-switch tag views read the new root while the old lease keeps its root.
fc view-open -tag staged -ttl 2m >"$work/staged-new.json"
test "$(cat "$(json_field rootPath "$work/staged-new.json")/app/arch")" = arm64
test "$(cat "$stagedOld/app/arch")" = amd64
fc view-get -token "$stagedToken" >"$work/staged-held.json"
test "$(json_field rootPath "$work/staged-held.json")" = "$stagedOld"
fc view-close -token "$stagedToken" >/dev/null
fc view-close -token "$(json_field token "$work/staged-mid.json")" >/dev/null
fc view-close -token "$(json_field token "$work/staged-chain-view.json")" >/dev/null
fc view-close -token "$(json_field token "$work/staged-new.json")" >/dev/null
fc export -tags stable -out "$work/exported" >"$work/export.json"
fc verify-layout -layout "$work/exported" >"$work/verify-layout.json"
"$binary" -store "$work/roundtrip" import -layout "$work/exported" -ref stable -tag arm -platform linux/arm64/v8 >"$work/reimport.json"
"$binary" -store "$work/roundtrip" unpack -tag arm >"$work/rebuilt.json"
fc audit -deep >"$work/audit.json"
grep -o '"healthy":true' "$work/audit.json"
test "$(json_field chain "$work/arm.json")" = "$(json_field chain "$work/rebuilt.json")"
mkdir "$work/historical"
tar --no-same-owner --xattrs -xf "$root/testdata/v1-store.tar" -C "$work/historical"
"$binary" -store "$work/historical/store" inspect -tag demo -deep >"$work/historical-inspect.json"
"$binary" -store "$work/historical/store" unpack -tag demo >"$work/historical-v1.json"
grep -F '"built":0,"reused":2' "$work/historical-v1.json"
"$binary" verify-layout -layout "$work/historical/oci-export" >"$work/historical-layout.json"
printf 'LayerStitch demonstration passed. Receipts and layouts: %s\n' "$work"
