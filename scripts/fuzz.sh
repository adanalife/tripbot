#!/usr/bin/env bash
# Fuzz every Fuzz* target for FUZZTIME each (default 1m), one at a time: Go
# fuzzes one target per invocation. Targets are found by listing, so a new one
# needs no entry here. A crasher is written under the package's testdata/fuzz/
# by `go test`; the run goes on to the remaining targets and exits 1 at the end.
set -uo pipefail

fuzztime="${FUZZTIME:-1m}"
failed=()

while IFS= read -r pkg; do
  while IFS= read -r target; do
    echo "::group::${pkg} ${target}"
    go test -run '^$' -fuzz "^${target}\$" -fuzztime "${fuzztime}" "${pkg}" ||
      failed+=("${pkg} ${target}")
    echo "::endgroup::"
  done < <(go test -list '^Fuzz' "${pkg}" | grep '^Fuzz')
done < <(grep -rl --include='*_test.go' '^func Fuzz' . | xargs -n1 dirname | sort -u)

if ((${#failed[@]})); then
  printf 'crasher: %s\n' "${failed[@]}" >&2
  exit 1
fi
