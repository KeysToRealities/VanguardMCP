#!/bin/bash
# ApplicationStart: run the collector with the new binary.
# "restart" rather than "start": if anything left the old process running,
# a plain start would do nothing and the old binary would keep serving.
# Stopping and starting also resets systemd's NRestarts counter to 0,
# which validate.sh relies on.
set -euo pipefail
systemctl restart vanguard
