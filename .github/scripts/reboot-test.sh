#!/bin/bash
# Prove that an installed box survives reboots (workflow reboot): a real VM,
# Ubuntu's own cloud image and kernel under QEMU, really rebooted.
#
#   reboot-test.sh IMAGE DIST VERSION KEY.pub
#
# IMAGE is an ubuntu-24.04-server-cloudimg, DIST a release signed with KEY
# (sign-test-release.sh). Run as root; needs KVM. What happens inside is in
# reboot-guest.sh.
set -euo pipefail
image=$(realpath "$1") dist=$(realpath "$2") version=$3 key=$(realpath "$4")
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
cd "$work"
[ -c /dev/kvm ] || { echo "no /dev/kvm on this host: this test needs a real VM" >&2; exit 1; }

ssh-keygen -q -t ed25519 -N '' -f id
cat >user-data <<CLOUD
#cloud-config
disable_root: false
users:
  - name: root
    ssh_authorized_keys: ["$(cat id.pub)"]
CLOUD
echo 'instance-id: hanrel-reboot' >meta-data
cloud-localds seed.img user-data meta-data
qemu-img create -q -f qcow2 -F qcow2 -b "$image" disk.qcow2 40G

# Not QEMU's default 10.0.2.0/24: rootless Docker's own network uses it.
power_on() {
	qemu-system-x86_64 -accel kvm -cpu host -smp 4 -m 6G -display none -daemonize -pidfile pid \
		-serial "file:console.log" \
		-drive file=disk.qcow2,if=virtio -drive file=seed.img,if=virtio,format=raw \
		-netdev user,id=n,net=10.99.0.0/24,hostfwd=tcp:127.0.0.1:2222-:22 -device virtio-net-pci,netdev=n
}
power_cut() { kill -KILL "$(cat pid)"; while kill -0 "$(cat pid)" 2>/dev/null; do sleep 0.1; done; }
finish() {
	local code=$?
	[ "$code" = 0 ] || tail -n 60 console.log
	kill -KILL "$(cat pid)" 2>/dev/null || true
	exit "$code"
}
trap finish EXIT
opts=(-i id -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5 -o ServerAliveInterval=10)
vm() { ssh "${opts[@]}" -p 2222 root@127.0.0.1 "$@"; }

boot=none
# booted waits until the VM answers with a boot id it did not have before.
booted() {
	local id
	for _ in $(seq 180); do
		id=$(vm cat /proc/sys/kernel/random/boot_id 2>/dev/null) || id=$boot
		if [ -n "$id" ] && [ "$id" != "$boot" ]; then
			boot=$id
			echo "== booted: $id"
			return
		fi
		sleep 1
	done
	echo "FAIL: the VM did not boot" >&2
	exit 1
}
reboot_vm() { vm systemctl reboot || true; booted; }
guest() { vm "bash /root/t/reboot-guest.sh$(printf ' %q' "$@")"; } # ssh joins its arguments: quote them for the shell inside

power_on
booted
vm cloud-init status --wait >/dev/null
vm 'uname -r; aa-enabled; cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns'
vm mkdir -p /root/t
scp "${opts[@]}" -q -P 2222 -r "$dist" "$key" "$here/reboot-guest.sh" root@127.0.0.1:/root/t/
guest install "/root/t/$(basename "$dist")" "$version" "/root/t/$(basename "$key")"

reboot_vm
guest back "after a reboot"

# Two other owners of nftables rules at boot. nftables.service starts with
# "flush ruleset": the reason the floor has its own unit. And no clean
# shutdown this time.
vm 'ufw allow 22/tcp && ufw allow 80/tcp && ufw --force enable && systemctl enable nftables.service && sync' >/dev/null
power_cut
power_on
booted
guest back "after a power cut, with ufw and nftables.service enabled"

vm 'mv /etc/hanrel/egress.nft /root/ && sync'
reboot_vm
guest no-table
vm 'mv /root/egress.nft /etc/hanrel/ && systemctl --user -M hanrel@ reset-failed docker; systemctl --user -M hanrel@ restart docker'
guest back "after putting the egress table back and restarting Docker"

vm 'mv /etc/hanrel/host-egress.nft /root/ && sync'
reboot_vm
guest no-floor
vm 'mv /root/host-egress.nft /etc/hanrel/ && sync'
reboot_vm
guest back "after putting the host floor back and a reboot"
