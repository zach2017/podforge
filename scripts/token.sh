#!/usr/bin/env bash
# Print the dashboard admin token.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster
admin_token
echo
