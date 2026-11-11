#!/bin/bash
# AfterInstall: the binary has been copied to /opt/vanguard; make it executable.
set -euo pipefail
chmod 755 /opt/vanguard/vanguard
