#!/bin/sh
# Installs or upgrades raymontool-agent as a systemd service. Run as root:
#   sudo ./install-agent.sh http://raymontool-host:2222 <pin>   first install
#   sudo ./install-agent.sh                                     upgrade
# raymontool shows the first command when a system is added. The token is read
# from the terminal so it stays out of shell history and ps.
#
# The program is taken from dist/ (build.sh) or from a release download placed
# next to this script.
set -eu

conf=/etc/raymontool-agent
state=/var/lib/raymontool-agent
rules=/etc/udev/rules.d/60-raymontool-nvme.rules
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)

say() { printf '%s\n' "$*" >&2; }
die() {
	say "install-agent: $*"
	exit 1
}
usage() {
	say "usage: $0 http://raymontool-host:2222 <pin>   first install"
	say "       $0                                     upgrade, keeping the settings"
	exit 2
}

[ "$(id -u)" -eq 0 ] || die "run as root: sudo $0"
server=
pin=
case $# in
0)
	if [ ! -f "$conf/agent.env" ] || [ ! -f "$conf/token" ]; then usage; fi
	;;
2)
	server=$1
	pin=$2
	case $server in
	http://?* | https://?*) ;;
	*) die "the server address must start with http:// or https://" ;;
	esac
	case $server in
	*[[:space:]\'\"]*) die "the server address must not contain spaces or quotes" ;;
	esac
	case $pin in
	*[!0-9a-fA-F]*) die "the pin must be the 64 characters shown as \"public key\"" ;;
	esac
	[ "${#pin}" -eq 64 ] || die "the pin must be the 64 characters shown as \"public key\""
	;;
*) usage ;;
esac
if ! command -v systemctl >/dev/null 2>&1 || [ ! -d /run/systemd/system ]; then
	die "this machine does not run systemd; use the Docker way instead (see README.md)"
fi

case $(uname -m) in
x86_64 | amd64) arch=amd64 ;;
aarch64 | arm64) arch=arm64 ;;
armv7l | armv8l) arch=armv7 ;;
armv6l) die "ARMv6 (Raspberry Pi 1 and Zero) is not supported" ;;
*) die "unsupported architecture: $(uname -m)" ;;
esac
name=raymontool-agent-linux-$arch
bin=$here/dist/$name
# note: a download next to the script wins only if it is newer than a local build.
if [ -f "$here/$name" ] && { [ ! -f "$bin" ] || [ -n "$(find "$here/$name" -newer "$bin")" ]; }; then
	bin=$here/$name
fi
[ -f "$bin" ] || die "$name not found. Run ./build.sh, or download it from the release page into $here"
sums=${bin%/*}/SHA256SUMS
if [ -f "$sums" ] && grep -q " $name\$" "$sums"; then
	(cd "${bin%/*}" && grep " $name\$" SHA256SUMS | sha256sum -c --quiet -) ||
		die "$bin does not match SHA256SUMS; download or build it again"
fi

smartctl=$(command -v smartctl) || {
	say "smartctl not found. Install smartmontools first, then run this again:"
	say "  Debian, Ubuntu, Raspberry Pi OS: apt-get install smartmontools"
	say "  Fedora: dnf install smartmontools    Arch: pacman -S smartmontools"
	exit 1
}

token=
if [ "$#" -eq 2 ]; then
	if [ -f "$conf/token" ]; then
		printf 'Token (empty keeps the current one): ' >&2
	else
		printf 'Token: ' >&2
	fi
	if [ -t 0 ]; then
		# note: the EXIT trap restores echo on every way out, INT/TERM exit into it.
		trap 'stty echo' EXIT
		trap 'exit 130' INT TERM
		stty -echo
	fi
	read -r token || true
	if [ -t 0 ]; then
		stty echo
		trap - EXIT INT TERM
		say
	fi
	case $token in
	'') [ -f "$conf/token" ] || die "empty token" ;;
	*[!0-9a-f]*) die "the token must be the 64 characters shown in the add system dialog" ;;
	*) [ "${#token}" -eq 64 ] || die "the token must be the 64 characters shown in the add system dialog" ;;
	esac
fi

say "installing $bin"
id raymontool-agent >/dev/null 2>&1 ||
	useradd --system --user-group --no-create-home --shell /usr/sbin/nologin raymontool-agent
install -m 0755 "$bin" /usr/local/bin/raymontool-agent
install -d -m 0755 "$conf"
(
	umask 077
	[ -z "$server" ] || printf 'RAYMON_SERVER=%s\nRAYMON_PIN=%s\n' "$server" "$pin" >"$conf/agent.env"
	[ -z "$token" ] || printf '%s\n' "$token" >"$conf/token"
)

# NVMe controller nodes are root-only by default; give them to the disk group.
mkdir -p "${rules%/*}"
printf 'SUBSYSTEM=="nvme", KERNEL=="nvme[0-9]*", GROUP="disk", MODE="0660"\n' >"$rules"
if ! { udevadm control --reload && udevadm trigger --subsystem-match=nvme && udevadm settle; } >/dev/null 2>&1; then
	say "warning: the NVMe udev rule could not be applied now; it takes effect after a reboot"
fi

install -m 0644 "$here/raymontool-agent.service" /etc/systemd/system/raymontool-agent.service
systemctl daemon-reload
systemctl enable --quiet raymontool-agent
# note: removed so that its reappearance and next change show this start.
# why: the agent touches this file when it starts and at every delivered report.
rm -f "$state/health"
since=$(date +%s)
systemctl restart raymontool-agent || die "the service did not start: journalctl -u raymontool-agent"

show_log() { journalctl -u raymontool-agent --since "@$since" -o cat --no-pager 2>/dev/null; }

# Wait for the first delivered report, a logged failure or a crash.
started=
delivery=
failure=
i=0
while [ "$i" -lt 40 ]; do
	sleep 1
	i=$((i + 1))
	if ! systemctl is-active --quiet raymontool-agent ||
		[ "$(systemctl show -p NRestarts --value raymontool-agent)" != 0 ]; then
		show_log | tail -n 20 >&2
		die "the service keeps failing to start (log above)"
	fi
	now=$(stat -c %y "$state/health" 2>/dev/null) || continue
	if [ -z "$started" ]; then
		started=$now
	elif [ "$now" != "$started" ]; then
		delivery=yes
		break
	fi
	failure=$(show_log | grep -E '"msg":"(server not ready|report not delivered)"' | tail -n 1) || true
	[ -z "$failure" ] || break
done
if [ -n "$delivery" ]; then
	say "the service is running and the server accepted its first report"
else
	say "warning: the service is running but has not reached the server yet."
	[ -z "$failure" ] || say "  $(printf '%s\n' "$failure" | sed 's/.*"err":"//; s/"}$//; s/\\"/"/g')"
	say "  Check the address in $conf/agent.env, that TCP ports 2222 and 2224 of the server"
	say "  are reachable (firewall), and that the system still exists on the systems page."
	say "  It keeps retrying: journalctl -u raymontool-agent -f"
fi

# The disks the agent reads: whole disks by their stable names, else what
# smartctl --scan sees. Prints "device type" lines.
list_disks() {
	found=$(for link in /dev/disk/by-id/*; do
		case $link in *-part[0-9]*) continue ;; esac
		target=$(readlink -e -- "$link") || continue
		case ${target##*/} in
		sd[a-z] | sd[a-z][a-z] | hd[a-z] | vd[a-z] | xvd[a-z] | nvme[0-9]*n[0-9]* | mmcblk[0-9]) echo "$target auto" ;;
		esac
	done | sort -u)
	if [ -n "$found" ]; then
		printf '%s\n' "$found"
	else
		"$smartctl" --scan </dev/null | awk '$2 == "-d" {print $1, $3}'
	fi
}

# note: the same user, groups and capabilities as raymontool-agent.service.
# why: only that shows whether the service, not just root, can open the disk.
as_service() {
	systemd-run --quiet --wait --collect --pipe \
		-p User=raymontool-agent -p SupplementaryGroups=disk \
		-p "AmbientCapabilities=CAP_SYS_RAWIO CAP_SYS_ADMIN" \
		-p "CapabilityBoundingSet=CAP_SYS_RAWIO CAP_SYS_ADMIN" \
		-p NoNewPrivileges=yes -- "$@"
}

# note: smartctl's exit status is a bit mask; bits 0 and 1 mean the disk could
# not be opened or identified, the others describe the disk's health.
opens() {
	status=0
	"$@" </dev/null >/dev/null 2>&1 || status=$?
	[ $((status & 3)) -eq 0 ]
}

disks=$(list_disks)
total=0
readable=0
denied=
nvme=
while read -r dev type; do
	[ -n "$dev" ] || continue
	# note: root first. why: a disk even root cannot identify has no SMART
	# data (SD card, many virtual disks) and is not an installation problem.
	opens "$smartctl" -i -d "$type" "$dev" || continue
	total=$((total + 1))
	case $dev in */nvme*) nvme=yes ;; esac
	if opens as_service "$smartctl" -i -d "$type" "$dev"; then
		readable=$((readable + 1))
	else
		denied="$denied $dev"
	fi
done <<EOF
$disks
EOF
if [ -n "$denied" ]; then
	die "installed, but the service cannot read:$denied (root can). Reboot once and run sudo $0 again"
elif [ "$total" -eq 0 ]; then
	say "no disk with SMART data found (normal for SD cards and many virtual disks);"
	say "the machine's other values are still sent."
else
	say "the service can read $readable of $total disks"
fi
if [ -n "$nvme" ]; then
	version=$("$smartctl" --version | awk 'NR == 1 {print $2}')
	[ "$(printf '7.4\n%s\n' "$version" | sort -V | head -n 1)" = 7.4 ] ||
		say "warning: smartmontools $version cannot run NVMe self-tests (7.4 or newer can); health data works"
fi
say "status: systemctl status raymontool-agent    remove: sudo $here/uninstall-agent.sh"
