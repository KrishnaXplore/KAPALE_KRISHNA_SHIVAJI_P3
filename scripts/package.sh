#!/usr/bin/env bash
# package.sh: create KapaleKrishnaShivaji_P3.zip from git archive HEAD and
# verify no secrets, keys, or .env files are included.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

out="KapaleKrishnaShivaji_P3.zip"
rm -f "$out"
git archive --format=zip -o "$out" HEAD

if unzip -l "$out" | grep -E '(\.env($|\.)|\.key$|\.secrets/|service\.token)' | grep -v '\.env\.example'; then
  echo "FAIL: secret-like file found in $out"
  exit 1
fi

echo "PASS: created $out ($(wc -c < "$out" | xargs) bytes, $(unzip -l "$out" | tail -1 | awk '{print $2}') files), no secrets included."
