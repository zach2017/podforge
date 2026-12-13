#!/usr/bin/env bash
# Bring up everything: kind cluster, Istio, secrets, images, podforge.
# Every step is idempotent, so this is also how you apply changes.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

here="${ROOT}/scripts"
bash "${here}/00-prereqs.sh"
bash "${here}/10-cluster.sh"
bash "${here}/20-istio.sh"
bash "${here}/30-secrets.sh"
bash "${here}/40-images.sh"
bash "${here}/50-deploy.sh"

step "podforge is up"
cat >&2 <<MSG

    Dashboard    $(dashboard_url)
    Admin token  scripts/token.sh   (or: make token)

    The certificate comes from a local CA your browser does not know yet.
    Either accept the warning, or trust the CA once:  scripts/trust-ca.sh

    Next:
      1. Sign in and create a workspace.
      2. Issue a certificate for your SSH key (SSH certificates > Issue certificate)
         and save it next to the key as <key>-cert.pub.
      3. scripts/pf-ssh <workspace>-0

    scripts/status.sh shows what is running; scripts/smoke-test.sh checks the
    whole path end to end; scripts/down.sh removes the cluster.

MSG
