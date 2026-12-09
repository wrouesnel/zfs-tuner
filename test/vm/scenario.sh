#!/usr/bin/env bash
# Runs inside the test VM, as root (see run.sh). Builds a deliberately misconfigured pool, runs
# a workload on it, and checks zfs-tuner's report, tune, rollback and experiment commands.
set -uo pipefail

zt=/home/tester/zfs-tuner
out=/root/out
mkdir -p "$out"
failures=0

pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }
check() { # check "description" command...
	local desc=$1
	shift
	if "$@"; then pass "$desc"; else fail "$desc"; fi
}
section() { printf '\n##### %s\n' "$*"; }
param() { cat "/sys/module/zfs/parameters/$1"; }
prop() { zfs get -H -o value "$1" "$2"; }

section "Setup"
modprobe zfs
# Cloud kernels ship bfq in linux-modules-extra.
modprobe bfq 2>/dev/null || { DEBIAN_FRONTEND=noninteractive apt-get install -qq -y "linux-modules-extra-$(uname -r)" >/dev/null && modprobe bfq; }
zfs version
mapfile -t disks < <(ls /dev/disk/by-id/ | grep -E '^scsi-0QEMU.*ztdisk[0-9]$' | sort)
[ "${#disks[@]}" = 3 ] || { echo "expected 3 test disks, found: ${disks[*]}"; exit 1; }
dev() { readlink -f "/dev/disk/by-id/$1" | xargs basename; }
slow=$(dev "${disks[2]}")
first=$(dev "${disks[0]}")
echo "disks: ${disks[*]} (slow: $slow)"

# Every bad setting a rule should catch:
zpool create -f -o ashift=9 -O compression=off -O atime=on -O relatime=off -O xattr=on \
	tank raidz1 "${disks[@]/#//dev/disk/by-id/}"
zfs create -o sync=always tank/db
zfs create tank/data
zfs create -o dedup=on tank/dedup
zfs create -V 512M -o volblocksize=8K tank/vol
echo bfq >"/sys/block/$first/queue/scheduler"
sysctl -q vm.zone_reclaim_mode=1
echo $((256 << 20)) >/sys/module/zfs/parameters/zfs_arc_max # small ARC: reads go to disk
echo 1 >/sys/module/zfs/parameters/zfs_vdev_async_write_min_active
echo 1 >/sys/module/zfs/parameters/zfs_vdev_async_write_max_active # starve async writes
echo $((32 << 20)) >/sys/module/zfs/parameters/zfs_dirty_data_max # throttle early
dd if=/dev/urandom of=/tank/dedup/unique bs=1M count=64 status=none # dedup saving nothing
zpool status tank

orig_async=$(param zfs_vdev_async_write_max_active)
orig_dirty=$(param zfs_dirty_data_max)

section "Workload"
cat >/root/workload.fio <<'EOF'
[global]
ioengine=psync
time_based=1
runtime=3600
size=384m
[mixed]
directory=/tank/data
rw=randrw
rwmixread=40
bs=16k
numjobs=2
[sync]
directory=/tank/db
rw=randwrite
bs=8k
fsync=1
numjobs=1
EOF
# Lay the files out first, so the measured workload doesn't include file creation.
fio --create_only=1 --output=/dev/null /root/workload.fio
fio --output=/dev/null /root/workload.fio &
fio_pid=$!
sleep 10

section "report"
"$zt" report --duration 40s --interval 5s --format json >"$out/report.json" 2>"$out/report.err"
check "report runs" test -s "$out/report.json"
"$zt" report --input /dev/null >/dev/null 2>&1 && fail "report accepts a non-recording" || pass "report rejects a non-recording"
python3 - "$out/report.json" <<'EOF' | tee "$out/report-check.txt"
import json, sys
rep = json.load(open(sys.argv[1]))
found = {(f["rule"]) for f in rep["findings"]}
# Settings: these must always be found.
# pool.ashift is not here: ZFS raises ashift=9 to 12 on these 4K-sector disks by itself.
required = ["dataset.compression", "dataset.atime", "dataset.xattr", "dataset.sync",
            "pool.dedup", "dataset.zvol-volblocksize", "os.io-scheduler", "os.zone-reclaim", "arc.max-small",
            "perf.bottleneck"]
# Behaviour under the workload: expected, but timing-dependent.
expected = ["perf.slow-device", "perf.write-throttle", "arc.hit-ratio"]
for r in required:
    print(("PASS" if r in found else "FAIL") + ": finding " + r)
for r in expected:
    print(("PASS" if r in found else "WARN") + ": finding " + r + " (workload-dependent)")
for f in rep["findings"]:
    if f["rule"] == "perf.bottleneck":
        print("INFO: bottleneck: " + f["title"])
        for e in f["evidence"]:
            print("INFO:   " + e)
        for t in f.get("trials") or []:
            print("INFO:   trial " + t["id"])
print("INFO: all findings: " + ", ".join(sorted(found)))
EOF
failures=$((failures + $(grep -c '^FAIL' "$out/report-check.txt")))
"$zt" collect --duration 10s --interval 2s -o "$out/recording.json" 2>/dev/null
check "collect writes a recording that report can read" bash -c "'$zt' report --input '$out/recording.json' --no-metrics >'$out/report-from-file.txt'"
"$zt" report --duration 20s --interval 5s >"$out/report.txt" 2>&1

section "tune (dry run)"
"$zt" tune --duration 0s >"$out/tune-dry.txt" 2>&1
cat "$out/tune-dry.txt"
check "dry run changes nothing" test "$(prop compression tank)" = off

section "tune --apply --persist"
"$zt" tune --duration 0s --apply --persist >"$out/tune.txt" 2>&1
cat "$out/tune.txt"
check "compression=lz4" test "$(prop compression tank)" = lz4
check "relatime=on" test "$(prop relatime tank)" = on
check "xattr=sa" test "$(prop xattr tank)" = sa
check "dedup=off on tank/dedup" test "$(prop dedup tank/dedup)" = off
check "scheduler no longer bfq" bash -c "! grep -q '\[bfq\]' /sys/block/$first/queue/scheduler"
check "zone_reclaim_mode=0" test "$(sysctl -n vm.zone_reclaim_mode)" = 0
check "review-risk sync=always left alone" test "$(prop sync tank/db)" = always
check "sysctl persisted" grep -q 'vm.zone_reclaim_mode = 0' /etc/sysctl.d/90-zfs-tuner.conf
check "scheduler persisted in a udev rule" grep -q 'ztdisk1' /etc/udev/rules.d/90-zfs-tuner.rules
udevadm verify /etc/udev/rules.d/90-zfs-tuner.rules >/dev/null 2>&1 && pass "udev rule file is valid" ||
	{ command -v udevadm >/dev/null && udevadm verify --help >/dev/null 2>&1 && fail "udev rule file is valid" || echo "SKIP: udevadm verify unavailable"; }

section "tune --rule dataset.sync (review-risk action, opted in)"
"$zt" tune --duration 0s --apply --only dataset.sync --rule dataset.sync >"$out/tune-sync.txt" 2>&1
check "sync=standard when opted in" test "$(prop sync tank/db)" = standard

section "rollback --all"
"$zt" history
"$zt" rollback --all >"$out/rollback.txt" 2>&1
cat "$out/rollback.txt"
check "compression restored (inherited default)" test "$(zfs get -H -o value,source compression tank | tr '\t' ' ')" = "off local"
check "relatime restored" test "$(prop relatime tank)" = off
check "xattr restored" test "$(prop xattr tank)" = on
check "dedup restored" test "$(prop dedup tank/dedup)" = on
check "sync restored" test "$(prop sync tank/db)" = always
check "scheduler restored to bfq" grep -q '\[bfq\]' "/sys/block/$first/queue/scheduler"
check "zone_reclaim_mode restored" test "$(sysctl -n vm.zone_reclaim_mode)" = 1
check "sysctl file removed" test ! -e /etc/sysctl.d/90-zfs-tuner.conf
check "udev file removed" test ! -e /etc/udev/rules.d/90-zfs-tuner.rules
check "second rollback has nothing to do" bash -c "'$zt' rollback | grep -q 'Nothing to roll back'"

section "experiment (list)"
# One recording for listing and running, so both see the same proposed trials.
"$zt" collect --duration 30s --interval 5s -o "$out/experiment-recording.json" 2>/dev/null
"$zt" experiment -i "$out/experiment-recording.json" >"$out/trials.txt" 2>&1
cat "$out/trials.txt"

section "experiment: proposed queue/throttle trials"
trial_args=()
for id in $(grep -oE '^  (queue|dirty|aggregation)\.[^ ]+' "$out/trials.txt"); do trial_args+=(--trial "$id"); done
if [ "${#trial_args[@]}" = 0 ]; then
	fail "no queue/throttle trials were proposed for a starved async write queue"
else
	"$zt" experiment -i "$out/experiment-recording.json" "${trial_args[@]}" --rounds 2 --window 20s --settle 5s \
		-o "$out/experiments.json" >"$out/experiments.txt" 2>&1
	check "experiment completes" test $? -eq 0
	cat "$out/experiments.txt"
	check "experiment leaves its settings as they were" test "$(param zfs_vdev_async_write_max_active)" = "$orig_async"
	python3 - "$out/experiments.json" <<'EOF'
import json, sys
for r in json.load(open(sys.argv[1]))["results"]:
    print("INFO: trial %s: %s (%s), mean improvement %.1f%%, kept=%s" % (r["trial"]["id"], r["verdict"], r["reason"], r["mean_improvement_pct"], r["kept"]))
EOF
fi

section "apply an experiment's results"
if [ ! -s "$out/experiments.json" ]; then
	fail "no experiment results to apply"
else
	"$zt" apply "$out/experiments.json" --dry-run >"$out/apply-dry.txt" 2>&1
	check "apply --dry-run reads the results" test $? -eq 0
	cat "$out/apply-dry.txt"
	# Whether a trial wins depends on the workload, so make the first one a winner to apply.
	read -r target value before < <(python3 - "$out/experiments.json" "$out/won.json" <<'EOF'
import json, sys
d = json.load(open(sys.argv[1]))
first = d["results"][0]
first["verdict"] = "keep"
d["results"] = [first]
json.dump(d, open(sys.argv[2], "w"))
c = first["trial"]["changes"][0]
print(c["target"], c["value"], c["current"])
EOF
)
	echo "applying $target=$value (was $before before the experiment)"
	check "results record the value before the experiment" test "$before" = "$(param "$target")"
	"$zt" apply "$out/won.json" --persist >"$out/apply.txt" 2>&1
	check "apply makes the winning change" test "$(param "$target")" = "$value"
	cat "$out/apply.txt"
	check "apply --persist writes the modprobe file" grep -q "options zfs $target=$value" /etc/modprobe.d/zfs-tuner.conf
	check "applying again changes nothing" bash -c "'$zt' apply '$out/won.json' | grep -q 'Nothing to change'"
	"$zt" rollback >/dev/null 2>&1
	check "rollback undoes apply" test "$(param "$target")" = "$before"
	check "rollback removes the modprobe file" test ! -e /etc/modprobe.d/zfs-tuner.conf
	echo 7 >"/sys/module/zfs/parameters/$target"
	"$zt" apply "$out/won.json" >"$out/apply-drift.txt" 2>&1 && fail "apply refuses a setting changed since the experiment" ||
		check "apply refuses a setting changed since the experiment" grep -q drifted "$out/apply-drift.txt"
	check "a refused apply changes nothing" test "$(param "$target")" = 7
	echo "$before" >"/sys/module/zfs/parameters/$target"
fi

section "experiment: custom trial, interrupted"
"$zt" experiment --change module:zfs_txg_timeout=10 --objective 'dmu_tx.delayed_pct:mean:lower' \
	--window 10s --settle 3s --rounds 1 >"$out/interrupted.txt" 2>&1 &
exp_pid=$!
# Interrupt during the trial window, while the change is applied.
for _ in $(seq 1 60); do
	[ "$(param zfs_txg_timeout)" = 10 ] && break
	sleep 1
done
check "custom trial applied its change" test "$(param zfs_txg_timeout)" = 10
sleep 5
kill -INT "$exp_pid"
wait "$exp_pid"
cat "$out/interrupted.txt"
check "interrupted experiment restored zfs_txg_timeout" test "$(param zfs_txg_timeout)" = 5
check "interruption reported" grep -q 'interrupted: its changes were rolled back' "$out/interrupted.txt"

section "final rollback"
"$zt" rollback --all >"$out/rollback2.txt" 2>&1
cat "$out/rollback2.txt"
check "async write max_active restored" test "$(param zfs_vdev_async_write_max_active)" = "$orig_async"
check "dirty_data_max restored" test "$(param zfs_dirty_data_max)" = "$orig_dirty"
check "no modprobe file left" test ! -e /etc/modprobe.d/zfs-tuner.conf

section "Teardown"
kill "$fio_pid" 2>/dev/null
wait "$fio_pid" 2>/dev/null
zpool destroy tank
cp -r /var/lib/zfs-tuner "$out/journals" 2>/dev/null || true

echo
if [ "$failures" = 0 ]; then
	echo "RESULT: all checks passed"
else
	echo "RESULT: $failures check(s) failed"
fi
exit "$failures"
