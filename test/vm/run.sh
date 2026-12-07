#!/usr/bin/env bash
# End-to-end test of zfs-tuner in a throwaway VM.
#
# Boots an Ubuntu cloud image under QEMU/KVM with three extra virtio-scsi disks presented as
# rotating 4K-sector drives (the third throttled by QEMU, to be a slow disk), installs ZFS and
# fio with cloud-init, then runs scenario.sh inside as root: a deliberately misconfigured pool
# under an fio workload, checked with report, tune --apply/--persist, rollback and experiment.
#
# Nothing touches the host's pools. Needs qemu-system-x86_64, qemu-img, genisoimage, ssh, and
# access to /dev/kvm.
#
#   test/vm/run.sh                 # build, boot, test, tear down
#   KEEP_VM=1 test/vm/run.sh       # leave the VM running afterwards (prints how to log in)
#   IMAGE=noble test/vm/run.sh     # Ubuntu release (noble = 24.04, OpenZFS 2.2)
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
image="${IMAGE:-noble}"
cache="${CACHE:-$HOME/.cache/zfs-tuner-vm}"
work="${WORK:-$cache/run-$image}"
base="$cache/$image-server-cloudimg-amd64.img"
port="${SSH_PORT:-$((20000 + RANDOM % 20000))}"

log() { printf '\n=== %s\n' "$*" >&2; }

mkdir -p "$cache"
if [ ! -f "$base" ]; then
	log "Downloading the $image cloud image"
	curl -fL -o "$base.part" "https://cloud-images.ubuntu.com/$image/current/$image-server-cloudimg-amd64.img"
	mv "$base.part" "$base"
fi

log "Building zfs-tuner"
(cd "$root" && CGO_ENABLED=0 go build -o "$cache/zfs-tuner" ./cmd/zfs-tuner)

rm -rf "$work"
mkdir -p "$work"
ssh-keygen -q -t ed25519 -N '' -C zfs-tuner-vm -f "$work/id"

cat >"$work/user-data" <<EOF
#cloud-config
users:
  - name: tester
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    ssh_authorized_keys: ["$(cat "$work/id.pub")"]
package_update: true
packages: [zfsutils-linux, fio, python3]
EOF
printf 'instance-id: zfs-tuner-vm\nlocal-hostname: zt-vm\n' >"$work/meta-data"
genisoimage -quiet -output "$work/seed.iso" -volid cidata -joliet -rock "$work/user-data" "$work/meta-data"

qemu-img create -q -f qcow2 -b "$base" -F qcow2 "$work/os.qcow2" 12G
disks=()
for i in 1 2 3; do
	qemu-img create -q -f qcow2 "$work/disk$i.qcow2" 4G
	throttle=""
	# disk3 is the slow disk: a few hundred IOPS, as a failing or SMR drive might manage.
	[ "$i" = 3 ] && throttle=",throttling.iops-total=150,throttling.bps-total=$((8 * 1024 * 1024))"
	disks+=(-drive "file=$work/disk$i.qcow2,if=none,id=d$i,format=qcow2,cache=none,aio=native$throttle"
		-device "scsi-hd,drive=d$i,bus=scsi0.0,serial=ztdisk$i,rotation_rate=7200,physical_block_size=4096,logical_block_size=512")
done

log "Booting the VM (ssh on 127.0.0.1:$port, console in $work/console.log)"
qemu-system-x86_64 -enable-kvm -cpu host -smp 4 -m 4096 -name zfs-tuner-vm \
	-display none -serial "file:$work/console.log" -daemonize -pidfile "$work/qemu.pid" \
	-drive "file=$work/os.qcow2,if=none,id=os,format=qcow2" -device virtio-blk-pci,drive=os,bootindex=0 \
	-drive "file=$work/seed.iso,if=virtio,format=raw,readonly=on" \
	-netdev "user,id=n0,hostfwd=tcp:127.0.0.1:$port-:22" -device virtio-net-pci,netdev=n0 \
	-device virtio-scsi-pci,id=scsi0 "${disks[@]}"

cleanup() {
	if [ "${KEEP_VM:-}" = 1 ]; then
		log "VM left running: ssh -i $work/id -p $port tester@127.0.0.1   (kill \$(cat $work/qemu.pid) to stop)"
		return
	fi
	[ -f "$work/qemu.pid" ] && kill "$(cat "$work/qemu.pid")" 2>/dev/null || true
}
trap cleanup EXIT

sshopts=(-i "$work/id" -p "$port" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5)
vm() { ssh "${sshopts[@]}" tester@127.0.0.1 "$@"; }

log "Waiting for cloud-init (installs ZFS and fio)"
up=""
for _ in $(seq 1 120); do
	vm true 2>/dev/null && up=1 && break
	sleep 5
done
if [ -z "$up" ]; then
	log "The VM didn't come up within 10 minutes. Console:"
	tail -n 40 "$work/console.log" >&2
	exit 1
fi
vm 'cloud-init status --wait >/dev/null; cloud-init status'

scpopts=(-q -i "$work/id" -P "$port" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR)
scp "${scpopts[@]}" "$cache/zfs-tuner" "$here/scenario.sh" tester@127.0.0.1:

log "Running the scenario"
set +e
vm 'sudo bash ./scenario.sh' 2>&1 | tee "$work/results.log"
status=${PIPESTATUS[0]}
set -e
vm 'sudo tar -C /root -cf - out' | tar -C "$work" -xf - || true

log "Scenario exit status $status; results in $work"
exit "$status"
