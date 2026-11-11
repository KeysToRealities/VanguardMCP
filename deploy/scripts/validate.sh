#!/bin/bash
# ValidateService: pass only if the collector is running 15 seconds after start
# and systemd never had to restart it.
#
# Checking "is it active?" alone isn't enough: with Restart=always and
# RestartSec=5, a build that crashes on start comes back every 5 seconds and
# can look active at the moment of the check. Any restart fails the deployment,
# and CodeDeploy rolls back to the last good revision.
set -uo pipefail

sleep 15
RESTARTS=$(systemctl show -p NRestarts --value vanguard)

if ! systemctl is-active --quiet vanguard || [ "$RESTARTS" != "0" ]; then
  echo "vanguard is not healthy (restarts: ${RESTARTS:-unknown})"
  journalctl -u vanguard -n 50 --no-pager
  exit 1
fi

echo "vanguard is healthy (running, 0 restarts)"
