#!/bin/sh
set -eu
test "$#" -eq 1
root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
binary=${LAYERSTITCH_BIN:-"$root/bin/layerstitch"}
fixture=${LAYERSTITCH_FIXTURE:-"$root/bin/layerstitch-fixture"}
test -x "$binary" && test -x "$fixture"
mkdir -m 700 -- "$1"
work=$(CDPATH= cd -- "$1" && pwd)
"$fixture" serve -zstd -ready-file "$work/registry.url" >"$work/registry.log" 2>&1 &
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
"$fixture" generate -zstd -out "$work/zstd-layout"
fc import -layout "$work/zstd-layout" -ref mixed -tag mixed -platform linux/amd64 >"$work/mixed-pull.json"
fc import -layout "$root/testdata/v1" -ref alias -tag alias -platform linux/amd64 >"$work/alias.json"
halt
trap - EXIT
fc unpack -tag mixed >"$work/mixed-unpack.json"
grep -F '"built":3,"reused":0' "$work/mixed-unpack.json"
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
fc export -tags stable -out "$work/exported" >"$work/export.json"
fc verify-layout -layout "$work/exported" >"$work/verify-layout.json"
"$binary" -store "$work/roundtrip" import -layout "$work/exported" -ref stable -tag arm -platform linux/arm64/v8 >"$work/reimport.json"
"$binary" -store "$work/roundtrip" unpack -tag arm >"$work/rebuilt.json"
fc export -tags mixed -out "$work/mixed-plain" >"$work/mixed-plain.json"
fc verify-layout -layout "$work/mixed-plain" >"$work/mixed-plain-layout.json"
fc export -tags mixed -out "$work/mixed-compat" -gzip-compatible >"$work/mixed-compat.json"
grep -o '"reencodedLayers":1' "$work/mixed-compat.json"
fc verify-layout -layout "$work/mixed-compat" >"$work/mixed-compat-layout.json"
"$binary" -store "$work/mixed-compat-store" import -layout "$work/mixed-compat" -ref mixed -tag compat -platform linux/amd64 >"$work/mixed-compat-import.json"
"$binary" -store "$work/mixed-compat-store" unpack -tag compat >"$work/mixed-compat-unpack.json"
test "$(json_field chain "$work/mixed-unpack.json")" = "$(json_field chain "$work/mixed-compat-unpack.json")"
fc export -tags stable -out "$work/compat" -gzip-compatible >"$work/compat-export.json"
fc verify-layout -layout "$work/compat" >"$work/compat-layout.json"
"$binary" -store "$work/compat-store" import -layout "$work/compat" -ref stable -tag compat -platform linux/arm64/v8 >"$work/compat-import.json"
"$binary" -store "$work/compat-store" unpack -tag compat >"$work/compat-unpack.json"
test "$(json_field chain "$work/arm.json")" = "$(json_field chain "$work/compat-unpack.json")"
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
