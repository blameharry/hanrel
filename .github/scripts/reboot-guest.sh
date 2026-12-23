#!/bin/bash
# Runs as root inside the VM of reboot-test.sh, one phase per call:
#
#   install DIST VERSION KEY   install hanrel, deploy an app with a disk
#   back WHAT                  after a boot nobody touched: everything is up
#   firewalls                  what other firewalls do does not lose the floor
#   lost                       a floor that is lost anyway is noticed
#   no-table                   after a boot without Layer 1's table: nothing is
#   no-floor                   after a boot without the host floor: nothing is
#   fix-floor                  repair it the way the journal says
set -euo pipefail
fail() {
	echo "FAIL: $*" >&2
	journalctl -b --no-pager -n 60 -u hanrel -u hanrel-egress >&2 || true
	exit 1
}
pass() { echo "ok: $*"; }
uid() { id -u hanrel; }
as_hanrel() { (cd / && runuser -u hanrel -- env "XDG_RUNTIME_DIR=/run/user/$(uid)" "DOCKER_HOST=unix:///run/user/$(uid)/docker.sock" "$@"); }
page() { curl -fsS -m 5 -H 'Host: demo.apps.example.test' http://127.0.0.1/ 2>/dev/null; }
app() { as_hanrel docker ps -q --filter label=hanrel.deploy | head -n 1; }

install_phase() {
	sh "$1/install.sh" --domain apps.example.test --no-tls --from "$1" --version "$2" --trust-key "$3"
	runuser -u hanrel -- hanrel token bootstrap --data /var/lib/hanrel >/root/token
	export HANREL_TOKEN
	HANREL_TOKEN=$(cat /root/token)
	hanrel project create demo --repo https://github.com/octocat/Spoon-Knife.git >/dev/null
	hanrel service set demo web --disk-path /data >/dev/null
	hanrel deploy demo --wait
	page | grep -i fork >/dev/null || fail "the app is not served"
	as_hanrel docker exec "$(app)" sh -c 'echo kept >/data/probe'
	sync
	pass "installed, app with a disk deployed"
}

back() {
	local i=0 out egress user
	until page | grep -i fork >/dev/null; do
		i=$((i + 1))
		[ "$i" -le 180 ] || fail "$1: the app did not come back in 3 minutes"
		sleep 1
	done
	echo "app served $(cut -d. -f1 /proc/uptime) s after boot, hanrel retried $(systemctl show -p NRestarts --value hanrel) times"
	systemctl is-active --quiet hanrel hanrel-egress || fail "$1: a unit is not active"
	[ "$(as_hanrel docker exec "$(app)" cat /data/probe)" = kept ] || fail "$1: the disk lost its data"
	HANREL_TOKEN=$(cat /root/token) hanrel project list | grep '"name": "demo"' >/dev/null || fail "$1: the token or the project is gone"
	if systemctl is-active --quiet docker.service; then fail "$1: the rootful Docker daemon runs"; fi

	# Both egress layers, and what they are for: refused at once (a reset),
	# not a timeout, while the public internet works.
	nft list table inet hanrel_host_egress >/dev/null || fail "$1: no host egress floor"
	out=$(as_hanrel docker exec "$(app)" wget -T 10 -O /dev/null http://169.254.169.254/ 2>&1) && fail "$1: a container reached the metadata address"
	grep -i 'refused' <<<"$out" >/dev/null || fail "$1: metadata was not refused by the policy: $out"
	as_hanrel docker exec "$(app)" wget -q -T 20 -O /dev/null https://github.com/ || fail "$1: a container cannot reach the internet"

	# The floor is loaded before anything of hanrel's can run.
	egress=$(systemctl show -p ActiveEnterTimestampMonotonic --value hanrel-egress)
	user=$(systemctl show -p InactiveExitTimestampMonotonic --value "user@$(uid)")
	[ "$egress" -gt 0 ] && [ "$egress" -le "$user" ] || fail "$1: the floor came up at $egress, hanrel's user manager started at $user"
	if journalctl -b --no-pager | grep -i 'ordering cycle'; then fail "$1: systemd broke an ordering cycle"; fi
	pass "$1"
}

# firewalls: every way another firewall on the box restarts, reloads or stops,
# with hanrel running. The floor must be there after each, and nothing of
# hanrel's restarted.
firewalls() {
	local before cmd
	before=$(systemctl show -p MainPID --value hanrel)
	export DEBIAN_FRONTEND=noninteractive NEEDRESTART_SUSPEND=1
	while read -r cmd; do
		bash -c "$cmd" >/dev/null 2>&1 </dev/null || fail "$cmd: failed itself"
		nft list table inet hanrel_host_egress >/dev/null 2>&1 || fail "$cmd: the floor is gone"
		[ "$(systemctl show -p MainPID --value hanrel)" = "$before" ] || fail "$cmd: restarted hanrel"
		pass "the floor survives: $cmd"
	done <<-'CMDS'
		systemctl reload nftables
		systemctl restart nftables
		systemctl stop nftables
		systemctl start nftables
		ufw reload
		ufw disable
		ufw --force enable
		iptables -F && ip6tables -F
		ufw --force reset
		apt-get install -y -q firewalld
		firewall-cmd --reload
		firewall-cmd --complete-reload
		systemctl restart firewalld
		systemctl stop firewalld
		apt-get purge -y -q firewalld
	CMDS
	# The check by behaviour ran all along (every 30 s, and once more here).
	sleep 35
	if journalctl -b --no-pager -u hanrel | grep 'EGRESS POLICY NOT ENFORCED'; then fail "a false alarm"; fi
	journalctl -b --no-pager -o cat -u hanrel | grep 'host egress floor works' || fail "the floor was never tested"
	pass "no false alarm"
}

# egress_is WANT: GET /api/network says so within 70 s.
egress_is() {
	local i net
	for i in $(seq 70); do
		net=$(curl -fsS -H "Authorization: Bearer $(cat /root/token)" http://127.0.0.1:7070/api/network)
		if grep "\"egress\":\"$1\"" <<<"$net" >/dev/null; then
			echo "egress is $1 after $i s"
			return
		fi
		sleep 1
	done
	fail "egress is not $1: $net"
}

lost() {
	local out cmd net
	export HANREL_TOKEN
	HANREL_TOKEN=$(cat /root/token)
	egress_is enforced
	nft delete table inet hanrel_host_egress
	egress_is failing
	journalctl -b --no-pager -u hanrel | grep 'EGRESS POLICY NOT ENFORCED' >/dev/null || fail "nothing loud in the journal"
	if out=$(hanrel deploy demo --wait 2>&1); then fail "deployed without the floor"; fi
	grep 'failed a firewall check' <<<"$out" >/dev/null || fail "refused for another reason: $out"
	if grep -E 'systemctl|hanrel_host_egress' <<<"$out"; then fail "a team sees how the server is set up"; fi
	page | grep -i fork >/dev/null || fail "the running app was stopped"
	net=$(curl -fsS -H "Authorization: Bearer $HANREL_TOKEN" http://127.0.0.1:7070/api/network)
	cmd=$(sed -n 's/.*on the server, run: sudo \([^"]*\)".*/\1/p' <<<"$net")
	[ -n "$cmd" ] || fail "no advice in $net"
	echo "advice: $cmd"
	bash -c "$cmd" || fail "the advice does not work"
	egress_is enforced
	hanrel deploy demo --wait >/dev/null || fail "no deploy after the repair"
	as_hanrel docker exec "$(app)" cat /data/probe | grep kept >/dev/null || fail "the disk lost its data"
	pass "a lost floor is noticed, refuses deploys, stops nothing, and is repaired as advised"
}

# still_down WHY: for a minute, no app answers and hanrel does not run.
still_down() {
	local i
	for i in $(seq 60); do
		if page >/dev/null; then fail "$1: the app is served after $i s"; fi
		if systemctl is-active --quiet hanrel; then fail "$1: hanrel runs after $i s"; fi
		sleep 1
	done
}

no_table() {
	still_down "no egress table"
	systemctl is-active --quiet "user@$(uid)" || fail "hanrel's user manager is not up, so this proves nothing"
	journalctl -b --no-pager "_UID=$(uid)" | grep 'egress.nft' >/dev/null || fail "Docker was never tried"
	if pgrep -u hanrel -x dockerd; then fail "dockerd runs without the egress table"; fi
	if pgrep -f containerd-shim; then fail "a container runs without the egress table"; fi
	pass "without the egress table neither Docker, nor a container, nor hanrel starts"
}

no_floor() {
	still_down "no host floor"
	systemctl is-failed --quiet hanrel-egress || fail "hanrel-egress did not fail"
	if pgrep -u hanrel -x dockerd; then fail "dockerd runs without the host floor"; fi
	if pgrep -f containerd-shim; then fail "a container runs without the host floor"; fi
	if pgrep -u hanrel; then fail "something of hanrel's runs without the host floor"; fi
	systemctl is-active --quiet user@0 || fail "root's own user manager is down too"
	journalctl -b --no-pager -u "user@$(uid)" | grep 'the host egress floor .* is not loaded' || fail "the journal does not say why"
	pass "without the host floor neither Docker, nor a container, nor hanrel starts"
}

# fix_floor follows the journal's advice for a missing file, to the letter.
fix_floor() {
	local cmd
	cmd=$(journalctl -b --no-pager -o cat -u "user@$(uid)" | sed -n 's/.*is gone, run: \(.*\)\. Then: \(.*\)$/\1 \&\& \2/p' | tail -n 1)
	[ -n "$cmd" ] || fail "no advice in the journal"
	echo "advice: $cmd"
	bash -c "$cmd" || fail "the journal's advice does not work"
}

case $1 in
install) shift; install_phase "$@" ;;
back) back "$2" ;;
firewalls) firewalls ;;
lost) lost ;;
no-table) no_table ;;
no-floor) no_floor ;;
fix-floor) fix_floor ;;
*) fail "unknown phase $1" ;;
esac
