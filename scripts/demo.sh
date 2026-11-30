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
grep -o '"format":2' "$work/inspect.json"
fc view-pages -token "$token" >"$work/pages.json"
grep -o '"format":2' "$work/pages.json"
fc migrate >"$work/migrate.json"
grep -o '"migrated":0' "$work/migrate.json"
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
fc audit -deep >"$work/audit.json"
grep -o '"healthy":true' "$work/audit.json"
test "$(json_field chain "$work/arm.json")" = "$(json_field chain "$work/rebuilt.json")"
mkdir "$work/historical"
tar --no-same-owner --xattrs -xf "$root/testdata/v1-store.tar" -C "$work/historical"
"$binary" -store "$work/historical/store" inspect -tag demo -deep >"$work/historical-inspect.json"
"$binary" -store "$work/historical/store" unpack -tag demo >"$work/historical-v1.json"
grep -F '"built":0,"reused":2' "$work/historical-v1.json"
"$binary" verify-layout -layout "$work/historical/oci-export" >"$work/historical-layout.json"
"$binary" -store "$work/historical/store" view-open -tag demo -ttl 5m >"$work/historical-view.json"
grep -o '"format":1' "$work/historical-view.json"
legacy_token=$(json_field token "$work/historical-view.json")
legacy_root=$(json_field rootPath "$work/historical-view.json")
test -n "$legacy_token" && test -n "$legacy_root"
"$binary" -store "$work/historical/store" migrate -dry-run >"$work/historical-migrate-dry.json"
grep -o '"status":"pending"' "$work/historical-migrate-dry.json"
"$binary" -store "$work/historical/store" migrate >"$work/historical-migrate.json"
grep -o '"migrated":2' "$work/historical-migrate.json"
"$binary" -store "$work/historical/store" view-get -token "$legacy_token" >"$work/historical-held.json"
grep -o '"format":2' "$work/historical-held.json"
test "$(json_field rootPath "$work/historical-held.json")" = "$legacy_root"
"$binary" -store "$work/historical/store" view-pages -token "$legacy_token" >"$work/historical-pages.json"
grep -o '"format":2' "$work/historical-pages.json"
"$binary" -store "$work/historical/store" inspect -tag demo -deep >"$work/historical-paged.json"
grep -o '"verified":true' "$work/historical-paged.json"
"$binary" -store "$work/historical/store" unpack -tag demo >"$work/historical-reused.json"
grep -F '"built":0,"reused":2' "$work/historical-reused.json"
"$binary" -store "$work/historical/store" audit -deep >"$work/historical-audit.json"
grep -o '"healthy":true' "$work/historical-audit.json"
printf 'LayerStitch demonstration passed. Receipts and layouts: %s\n' "$work"
