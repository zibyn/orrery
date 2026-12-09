#!/bin/sh
# Runs inside the Sandbox from the Resource build.sh made: run.sh <dir on the
# Volume>. Prints one line per failing item: its key as runc.txt and runsc.txt
# list it, then " - " and what went wrong where the suite says. Any line not
# starting with pjdfstest, fsx or probe is a diagnostic.
res="$(cd "$(dirname "$0")" && pwd)"
export PATH="$res/bin:$PATH"
dir="$1"
mkdir -p "$dir/pjdfstest" "$dir/fsx" "$dir/probe" || exit 1

# pjdfstest: every numbered assertion of every .t file, run as prove would,
# one syscall directory per job (their sleeps dominate). An assertion that
# never printed ok (a script that died early) fails too; a TODO failure is
# not one.
out="$(mktemp -d)"
for d in $(cd "$res/pjdfstest/tests" && ls -d -- */); do
  d="${d%/}"
  mkdir -p "$dir/pjdfstest/$d" || exit 1
  (
    cd "$dir/pjdfstest/$d" || exit 1
    for t in "$res/pjdfstest/tests/$d"/*.t; do
      sh "$t" 2>/dev/null | awk -v t="$d/${t##*/}" '
        /^1\.\./ { n = substr($0, 4) + 0 }
        /^ok / { ok[$2] = 1 }
        /^not ok [0-9]+ # TODO/ { ok[$3] = 1 }
        /^not ok [0-9]+ - / { why[$3] = substr($0, index($0, " - ")) }
        END {
          if (n == 0) print "pjdfstest " t ":plan"
          for (i = 1; i <= n; i++) if (!(i in ok)) print "pjdfstest " t ":" i why[i]
        }'
    done >"$out/$d"
  ) &
done
wait
cat "$out"/*

# fsx, a fixed seed and op count, with and without mmap. The ops outside
# POSIX and runtime.md §17 are off: clone (-J), dedupe (-B) and exchange
# (-0) ranges, unshare (-u), write zeroes (-Y), atomic writes (-a),
# dontcache (-T). fsx probes the rest and disables what returns EOPNOTSUPP.
for mode in mmap nommap; do
  flags="-S 1 -N 20000 -J -B -0 -u -Y -a -T -P $dir/fsx"
  [ "$mode" = nommap ] && flags="$flags -R -W"
  # shellcheck disable=SC2086
  if ! fsx $flags "$dir/fsx/$mode" >"$dir/fsx/$mode.out" 2>&1; then
    echo "fsx $mode run"
    tail -n 60 "$dir/fsx/$mode.out"
  fi
  sed -n 's/^main: filesystem does not support \(.*\), disabling!$/\1/p' "$dir/fsx/$mode.out" |
    sed -e 's/^fallocate mode 0$/fallocate/' -e 's/^fallocate mode FALLOC_FL_//' -e 's/ | FALLOC_FL_KEEP_SIZE$//' |
    tr 'A-Z ' 'a-z_' | sed "s/^/fsx $mode /"
done

# The calls neither suite reaches.
cd "$dir/probe" && probe
