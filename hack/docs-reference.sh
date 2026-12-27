#!/usr/bin/env bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# hack/docs-reference.sh: writes the help of each command of cmd/ to
# docs/reference/<command>.txt, which docs/reference/commands.md shows. Long
# lines are wrapped.
set -euo pipefail

bin=$(mktemp -d)
trap 'rm -r "$bin"' EXIT
for dir in cmd/*/; do
  name=$(basename "$dir")
  # Not with go run: it also prints what it downloads.
  go build -o "$bin/$name" "./$dir"
  if [ "$name" = ectobase-ch-relay ]; then
    # It has no --help: without its one argument it logs its usage, and fails.
    help=$("$bin/$name" 2>&1 | sed 's/.* msg="\(.*\)"$/\1/' || true)
  else
    help=$("$bin/$name" --help 2>&1)
  fi
  # The default of --relay is the relay beside the daemon.
  help=${help//"$bin"/<its directory>}
  expand -t 4 <<<"$help" | awk '
    {
      match($0, /^ */); indent = substr($0, 1, RLENGTH); line = indent
      for (i = 1; i <= NF; i++) {
        if (length(line) > RLENGTH && length(line) + length($i) > 84) { sub(/ $/, "", line); print line; line = indent }
        line = line $i " "
      }
      sub(/ $/, "", line); print line
    }' > "docs/reference/$name.txt"
done
