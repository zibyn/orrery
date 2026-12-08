#!/usr/bin/env bash
# Builds what TestVolumePOSIXConformance (e2e/posix_test.go) hands a Sandbox as
# a Resource: pjdfstest and xfstests' fsx at pinned commits, and probe.c, all
# static so the glibc host's binaries run on the Alpine base. Needs curl and cc.
#   e2e/posix/build.sh <out-dir>
set -euo pipefail
out="$1"
here="$(cd "$(dirname "$0")" && pwd)"
PJDFSTEST_COMMIT=85a8aea9e685999ef0540392fd80535f873d7ff7
XFSTESTS_COMMIT=51346b3cce8c5a8b60b1ad890fa8773b558d0369 # v2026.12.07
CFLAGS=(-static -O2 -D_GNU_SOURCE -w)

src="$(mktemp -d)"
trap 'rm -rf "$src"' EXIT
mkdir -p "$out/bin" "$out/pjdfstest" "$src/fsx"

curl -fsSL "https://github.com/pjd/pjdfstest/archive/${PJDFSTEST_COMMIT}.tar.gz" | tar -xz -C "$src"
pjd="$src/pjdfstest-${PJDFSTEST_COMMIT}"
# configure.ac's answers for Linux glibc, without autotools. No HAVE_LCHMOD:
# glibc's lchmod fails on every symlink, and misc.sh only tests it on FreeBSD.
printf '#define %s 1\n' HAVE_SYS_SYSMACROS_H HAVE_FACCESSAT HAVE_FCHMODAT HAVE_FCHOWNAT \
  HAVE_FSTATAT HAVE_LINKAT HAVE_MKDIRAT HAVE_MKFIFOAT HAVE_MKNODAT HAVE_OPENAT \
  HAVE_POSIX_FALLOCATE HAVE_READLINKAT HAVE_RENAMEAT HAVE_SYMLINKAT HAVE_UTIMENSAT \
  HAVE_STRUCT_STAT_ST_ATIM HAVE_STRUCT_STAT_ST_CTIM HAVE_STRUCT_STAT_ST_MTIM >"$pjd/config.h"
cc "${CFLAGS[@]}" -I"$pjd" -o "$out/pjdfstest/pjdfstest" "$pjd/pjdfstest.c"
cp -R "$pjd/tests" "$out/pjdfstest/"

for f in ltp/fsx.c src/global.h src/statx.h; do
  curl -fsSL -o "$src/fsx/${f#*/}" \
    "https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git/plain/${f}?id=${XFSTESTS_COMMIT}"
done
printf '#define %s 1\n' HAVE_SYS_TYPES_H HAVE_SYS_STAT_H HAVE_SYS_TIME_H HAVE_SYS_IOCTL_H \
  HAVE_SYS_WAIT_H HAVE_STDLIB_H HAVE_UNISTD_H HAVE_ERRNO_H HAVE_STRING_H HAVE_SYS_FCNTL_H \
  HAVE_SYS_PARAM_H HAVE_LIBGEN_H HAVE_ASSERT_H STDC_HEADERS HAVE_STRINGS_H HAVE_ERR_H \
  HAVE_LINUX_FALLOC_H HAVE_SYS_MMAN_H HAVE_COPY_FILE_RANGE >"$src/fsx/config.h"
# Upstream gets getopt.h by way of the xfsprogs headers.
cc "${CFLAGS[@]}" -include getopt.h -I"$src/fsx" -o "$out/bin/fsx" "$src/fsx/fsx.c"

cc "${CFLAGS[@]}" -o "$out/bin/probe" "$here/probe.c"
cp "$here/run.sh" "$out/run.sh"
# pjdfstest's namegen pipes urandom through `openssl md5`; Alpine has no
# openssl command, and only the hex digest is used.
printf '#!/bin/sh\nmd5sum | cut -d" " -f1\n' >"$out/bin/openssl"
chmod 755 "$out/bin/openssl" "$out/run.sh"
