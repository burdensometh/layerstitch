#!/bin/sh
set -eu
binary=${1:?path to built CLI}
output=${2:?new tar path}
test ! -e "$output"
project=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
"$binary" -store "$scratch/store" import -layout "$project/testdata/v1" -ref multi -tag demo -platform linux/amd64
"$binary" -store "$scratch/store" unpack -tag demo
"$binary" -store "$scratch/store" pin -tag demo -name fixture-pin
"$binary" -store "$scratch/store" export -tags demo -out "$scratch/oci-export"
"$binary" -store "$scratch/store" verify-layout -layout "$scratch/oci-export"
"$binary" -store "$scratch/store" audit -deep
tar --format=posix --xattrs -cf "$output" -C "$scratch" store oci-export
sha256sum "$output"
