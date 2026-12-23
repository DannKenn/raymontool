#!/bin/sh
# Removes everything install-agent.sh added, including the token and the data
# still waiting to be sent. smartmontools stays installed. Run as root; it is
# harmless to run it twice.
set -eu

say() { printf '%s\n' "$*" >&2; }
[ "$(id -u)" -eq 0 ] || {
	say "run as root: sudo $0"
	exit 1
}
[ "$#" -eq 0 ] || {
	say "usage: $0"
	exit 2
}

unit=/etc/systemd/system/raymontool-agent.service
rules=/etc/udev/rules.d/60-raymontool-nvme.rules
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
	if [ -f "$unit" ]; then
		systemctl disable --quiet --now raymontool-agent
	fi
	rm -f "$unit"
	systemctl daemon-reload
	# note: clears a failed state left in memory; fails when there is none.
	systemctl reset-failed raymontool-agent >/dev/null 2>&1 || true
fi
rm -f "$unit" /usr/local/bin/raymontool-agent
if [ -f "$rules" ]; then
	rm -f "$rules"
	udevadm control --reload >/dev/null 2>&1 ||
		say "warning: udev was not reloaded; the NVMe rule is gone after a reboot"
fi
rm -rf /etc/raymontool-agent /var/lib/raymontool-agent
if id raymontool-agent >/dev/null 2>&1; then
	userdel raymontool-agent
fi
say "raymontool-agent removed. Remove the system on raymontool's systems page to revoke its token."
