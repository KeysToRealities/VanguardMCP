#!/bin/bash
# ApplicationStop: stop the running collector before the new binary is copied in.
# "|| true" so a service that is already stopped doesn't fail the deployment.
systemctl stop vanguard || true
