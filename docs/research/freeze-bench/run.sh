#!/bin/bash
# Freeze-and-stage spike driver (#310, ../running-commit-freeze-spike.md). Runs as root on the
# Node; everything lives under $S and the cgroup $CG, and `cleanup` removes it all.
# Build and copy first:  CGO_ENABLED=0 go build -o freezebench freezebench.go
#                        mkdir -p /var/tmp/spike-310/bin; cp freezebench /var/tmp/spike-310/bin/
#   run.sh setup                 loop images (ext4, XFS reflink), alpine lower (needs docker's alpine:3.22)
#   run.sh up <rt> <fs> [opts]   start container <rt>-<fs> (rt: runc|runsc) with rootfs overlay upper on <fs>
#   run.sh down <rt> <fs>
#   run.sh grid <rt> <fs> <reps> one container: gen each dirty set in it, then freeze+scan+copy
#                                (JOBS="1 8" copy parallelism, PRE=preflush fdatasyncs before the freeze)
#   run.sh vis <rt> <fs> <flush> unsynced writes, freeze, check upperdir; flush: none|sync
#   run.sh race <rt> <fs> <n>    freeze n times at random moments under a running writer, check order
# FA=exclusive switches runsc's --file-access (the Agent uses shared).
#   run.sh cleanup
set -u
S=/var/tmp/spike-310
CG=/sys/fs/cgroup/spike310
FB=$S/bin/freezebench
RUNSC="runsc --root $S/runsc-root --overlay2=none --host-uds=create --network=none"
PRE=${PRE:-}
GRID="1000:100 1000:500 1000:2048 10000:100 10000:500 10000:2048 30000:100 30000:500 30000:2048"

rt_cmd() { if [ "$1" = runc ]; then echo "runc --root $S/runc-root"; else echo "$RUNSC --file-access=${FA:-shared}"; fi; }

case "$1" in
setup)
  mkdir -p $S/bin $S/lower $S/runc-root $S/runsc-root
  truncate -s 12G $S/ext4.img; truncate -s 12G $S/xfs.img
  mkfs.ext4 -q -F $S/ext4.img
  mkfs.xfs -q -f -m reflink=1 $S/xfs.img
  for fs in ext4 xfs; do
    mkdir -p $S/mnt-$fs
    dev=$(losetup --direct-io=on -f --show $S/$fs.img); echo $dev > $S/$fs.loop
    mount $dev $S/mnt-$fs
  done
  cid=$(docker create alpine:3.22); docker export $cid | tar -C $S/lower -x; docker rm $cid >/dev/null
  mkdir -p $CG
  findmnt -no FSTYPE,OPTIONS $S/mnt-ext4 $S/mnt-xfs; xfs_info $S/mnt-xfs | grep -o 'reflink=[01]'
  ;;
up)
  rt=$2 fs=$3 id=$2-$3 B=$S/bundle-$2-$3 M=$S/mnt-$3/$2
  mkdir -p $B/rootfs $M/upper $M/work $M/staging
  mount -t overlay overlay -o lowerdir=$S/lower,upperdir=$M/upper,workdir=$M/work $B/rootfs
  mkdir -p $B/rootfs/data
  ( cd $B && rm -f config.json && runc spec )
  python3 - $B/config.json $S/bin $id <<'EOF'
import json, sys
p, bindir, id = sys.argv[1:]
c = json.load(open(p))
c["root"] = {"path": "rootfs", "readonly": False}
c["process"]["terminal"] = False
c["process"]["args"] = ["sleep", "100000000"]
c["mounts"].append({"destination": "/fb", "type": "bind", "source": bindir, "options": ["rbind", "ro"]})
c["linux"]["cgroupsPath"] = "/spike310/" + id
c["linux"]["namespaces"] = [n for n in c["linux"]["namespaces"] if n["type"] != "network"]
json.dump(c, open(p, "w"))
EOF
  $(rt_cmd $rt) run --detach --bundle $B $id </dev/null >/dev/null 2>$S/$id.err || { cat $S/$id.err; exit 1; }
  echo "up $id procs=$(cat $CG/$id/cgroup.procs | tr '\n' ' ')"
  ;;
down)
  id=$2-$3 B=$S/bundle-$2-$3
  $(rt_cmd $2) kill $id KILL 2>/dev/null; sleep 1; $(rt_cmd $2) delete -force $id 2>/dev/null
  umount $B/rootfs; rmdir $CG/$id 2>/dev/null; rm -rf $B $S/mnt-$3/$2
  ;;
grid)
  rt=$2 fs=$3 reps=$4 id=$2-$3 M=$S/mnt-$3/$2
  for g in $GRID; do
    n=${g%:*} mib=${g#*:}
    t0=$(date +%s.%N)
    $(rt_cmd $rt) exec $id /fb/freezebench gen /data/g $n $mib || exit 1
    t1=$(date +%s.%N)
    for r in $(seq $reps); do
      for j in ${JOBS:-1 8}; do
        rm -rf $M/staging; mkdir $M/staging
        echo "$rt $fs n=$n mib=$mib gen_s=$(awk "BEGIN{print $t1-$t0}") rep=$r $($FB freeze $CG/$id $M/upper $M/staging $j $PRE)"
      done
    done
    if [ $rt = runsc ]; then # what a pre-freeze flush would cost: exec alone, then exec sync
      for c in true sync; do
        a=$(date +%s%N); $(rt_cmd $rt) exec $id $c; b=$(date +%s%N)
        echo "$rt $fs n=$n mib=$mib exec_$c ms=$(( (b-a)/1000000 ))"
      done
    fi
    $(rt_cmd $rt) exec $id rm -rf /data/g
    rm -rf $M/staging; mkdir $M/staging
  done
  ;;
vis)
  rt=$2 fs=$3 flush=$4 id=$2-$3 M=$S/mnt-$3/$2 out=$S/vis-$2-$3.out
  rm -f $out
  setsid $(rt_cmd $rt) exec $id /fb/freezebench vis /data/vis >$out 2>&1 &
  until grep -q READY $out 2>/dev/null; do sleep 0.01; done
  t0=$(date +%s%N)
  case $flush in
    sync) $(rt_cmd $rt) exec $id sync ;;
    none) ;;
  esac
  t1=$(date +%s%N)
  echo 1 > $CG/$id/cgroup.freeze; until grep -q 'frozen 1' $CG/$id/cgroup.events; do :; done
  echo "$rt $fs fa=${FA:-shared} flush=$flush flush_ms=$(( (t1-t0)/1000000 )) $($FB check $M/upper/data/vis | tr '\n' ';')"
  echo 0 > $CG/$id/cgroup.freeze
  $(rt_cmd $rt) exec $id pkill -f freezebench; sleep 0.5
  $(rt_cmd $rt) exec $id rm -rf /data/vis
  ;;
race)
  rt=$2 fs=$3 n=$4 id=$2-$3 M=$S/mnt-$3/$2 out=$S/race-$2-$3.out
  rm -f $out
  setsid $(rt_cmd $rt) exec $id /fb/freezebench race /data/race >$out 2>&1 &
  until grep -q READY $out 2>/dev/null; do sleep 0.01; done
  for i in $(seq $n); do
    sleep 0.$((RANDOM % 9 + 1))
    echo 1 > $CG/$id/cgroup.freeze; until grep -q 'frozen 1' $CG/$id/cgroup.events; do :; done
    echo "$rt $fs fa=${FA:-shared} $($FB racecheck $M/upper/data/race)"
    echo 0 > $CG/$id/cgroup.freeze
  done
  $(rt_cmd $rt) exec $id pkill -f freezebench; sleep 0.5
  $(rt_cmd $rt) exec $id rm -rf /data/race
  ;;
cleanup)
  for b in $S/bundle-*; do [ -d "$b" ] || continue; n=${b#$S/bundle-}; $0 down ${n%-*} ${n#*-}; done
  for fs in ext4 xfs; do umount $S/mnt-$fs 2>/dev/null; [ -f $S/$fs.loop ] && losetup -d $(cat $S/$fs.loop); done
  umount $S/runsc-root/null-netns 2>/dev/null; rmdir $CG 2>/dev/null; rm -rf $S
  ;;
esac
