# podforge

Dev pods on Kubernetes that you create from a web dashboard and log in to over
SSH with short-lived certificates. Everything runs on a local
[kind](https://kind.sigs.k8s.io) cluster behind an Istio HTTPS gateway.

- **Workspaces**: one or more identical dev pods, each with its own persistent
  home directory. Create, scale, stop, start, restart and delete them from the
  dashboard.
- **Volumes**: create shared volumes and attach them to or detach them from
  workspaces.
- **SSH by certificate only**: a sidecar certificate authority signs client
  certificates; the dashboard decides which workspaces each certificate may
  enter, and that decision is delivered to the pods through a mounted volume.
- **A route per pod**: every pod gets `https://<pod>.<domain>` for its web
  port and `<pod>.ssh.<domain>` for SSH, both through the gateway.

```
make up        # kind cluster, Istio, secrets, images, podforge
make token     # admin token for the dashboard
kubectl --context kind-podforge -n podforge-workspaces port-forward pod/demo-0 3000:3000
make smoke     # end-to-end check through the gateway
```

Then open <https://podforge.localhost:8443>.

![The podforge dashboard: a table of workspaces with their pods, status and actions](docs/dashboard.png)

*The dashboard, here with the sample data of `make dev`.*

> **Status.** First release. Every part has tests that run without a
> cluster (see [Working on podforge](#working-on-podforge)), but the complete
> installation on kind with Istio has not been run where this was written.
> `make smoke` is the check for that: it walks the whole path on your cluster
> and names the step that fails.

## Contents

- [How it fits together](#how-it-fits-together)
- [Prerequisites](#prerequisites)
- [Quick start](#quick-start)
- [Connecting over SSH](#connecting-over-ssh)
- [How the SSH certificates work](#how-the-ssh-certificates-work)
- [Configuration](#configuration)
- [Replacing keys and tokens](#replacing-keys-and-tokens)
- [Security practices in this project](#security-practices-in-this-project)
- [What is deliberately simple](#what-is-deliberately-simple)
- [Working on podforge](#working-on-podforge)
- [Troubleshooting](#troubleshooting)
- [Repository layout](#repository-layout)

## How it fits together

```mermaid
flowchart LR
  you(["browser / ssh"])

  subgraph cluster["kind cluster"]
    gw["Istio ingress gateway"]

    subgraph control["control pod (namespace podforge-system)"]
      dash["dashboard<br/>UI and /api proxy"]
      prov["provisioner sidecar<br/>holds the Kubernetes token"]
      sign["cert-signer sidecar<br/>holds the SSH CA keys"]
      dash -->|"localhost"| prov
      prov -->|"Unix socket"| sign
    end

    subgraph workspaces["namespace podforge-workspaces"]
      ws["StatefulSet per workspace<br/>dev pods running sshd"]
      trust[("trust ConfigMap<br/>host key Secret")]
      vols[("home and shared volumes")]
      trust --> ws
      vols --> ws
    end

    gw -->|"VirtualService: dashboard"| dash
    gw -->|"VirtualService per pod: HTTP"| ws
    gw -->|"Gateway server and VirtualService per pod: SSH"| ws
    prov -->|"server-side apply"| ws
    prov --> trust
  end

  you -->|"127.0.0.1:8443 HTTPS"| gw
  you -->|"127.0.0.1:2222 TLS with SNI"| gw
```

**The control pod** has three containers, each with only what it needs:

| Container | Kind | Has | Does not have |
|---|---|---|---|
| `dashboard` | main | port 8080, the static UI | Kubernetes token, CA keys |
| `provisioner` | native sidecar | the service account token | CA keys, a listener outside the pod |
| `cert-signer` | native sidecar | the SSH CA private keys | Kubernetes token, any network listener |

The browser only ever talks to `dashboard`, which forwards `/api/` to the
provisioner on localhost. The provisioner asks the signer for certificates over
a Unix socket in a shared in-memory volume. The sidecars are
[native sidecar containers](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/)
(init containers with `restartPolicy: Always`): they start, and must be
healthy, before the dashboard starts.

**A workspace** is stored as one ConfigMap (its "record"). The provisioner
renders everything else from it with server-side apply and re-checks it every
minute:

| Object | Purpose |
|---|---|
| StatefulSet `<ws>` | the dev pods `<ws>-0`, `<ws>-1`, ... each with a `home` volume claim |
| Service `<ws>-hl` | headless; stable in-cluster names |
| Service `<ws>-N` | selects exactly one pod, so the gateway can address it |
| VirtualService `<ws>-N-http` | `https://<ws>-N.<domain>` to the pod's port 8080 |
| Gateway `<ws>-ssh` + VirtualService `<ws>-N-ssh` | `<ws>-N.ssh.<domain>`: TLS terminated at the gateway, TCP to the pod's sshd |
| ConfigMap `ssh-trust.<ws>` | user CA key and the certificates allowed in; mounted into the pods |
| Secret `ssh-host.<ws>` | the workspace's SSH host key and host certificate |

All of them are owned by the record, so deleting a workspace is one delete and
Kubernetes garbage-collects the rest. Home volumes are kept unless you tick
"also delete the home volumes".

Why SSH needs a Gateway server per pod: Istio routes TLS-terminated TCP by
*server entry*, selected by SNI. A single wildcard server would send every
connection to the first route. One server entry per pod on the same port gives
every pod its own name without needing a port per pod.

## Prerequisites

| Tool | Notes |
|---|---|
| Docker | running; give it at least 4 GB of memory |
| [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) | v0.28 or newer: its node image has Kubernetes 1.33+, the oldest version Istio 1.32 supports (podforge itself needs 1.29+ and a network plugin that enforces NetworkPolicies, which kind has had since v0.24) |
| kubectl | |
| [Helm](https://helm.sh/docs/intro/install/) | 3.8+ or 4 |
| openssl, ssh, ssh-keygen | present on macOS, Linux and WSL |
| curl | only for `make smoke` |

Chrome, Edge and Firefox resolve `*.localhost` to your machine without any
setup. Safari does not; see [Troubleshooting](#troubleshooting).

## Quick start

```bash
make up
```

This creates the cluster, installs Istio 1.32 from its Helm charts, generates
the secrets, builds three images, loads them into kind and installs the chart.
The first run takes a few minutes, mostly image pulls. Re-running it is safe
and is also how you apply changes. The Istio charts are downloaded once, into
`.podforge/charts`; your own `helm repo` list is not used or changed.

1. Open <https://podforge.localhost:8443> and sign in with the token that
   `make token` prints. The browser warns about the certificate until you
   trust the local CA: `make trust-ca` shows how.
2. **Create workspace**. Give it a name such as `demo`. Its pod `demo-0`
   appears as a bar that turns from straw (starting) to blue (ready). Click a
   free position in the row of bars to scale to that many pods.
3. Open the workspace row and choose **Open web page** to see
   `https://demo-0.podforge.localhost:8443`, served from inside the pod.
4. Set up SSH (next section).

`make smoke` runs all of this (and an SSH login) by itself and cleans up.
`make status` shows what is running. `make down` deletes the cluster.

## Connecting over SSH

1. In the dashboard open **SSH certificates > Issue certificate**. Paste your
   public key (`~/.ssh/id_ed25519.pub`), tick the workspaces it may enter and
   choose how long it is valid.
2. Download the certificate and save it next to your key with `-cert.pub`
   appended, for example `~/.ssh/id_ed25519-cert.pub`.
3. Connect:

   ```bash
   scripts/pf-ssh demo-0                 # shell in pod demo-0
   scripts/pf-ssh demo-0 -- uname -a     # run a command
   scripts/pf-ssh -i ~/.ssh/other demo-1
   ```

To use plain `ssh`, `scp`, `rsync` or an editor's Remote-SSH feature, add the
block that `make ssh-config` prints to `~/.ssh/config`; then
`ssh demo-0.ssh.podforge.localhost` works.

If you have no key, the dashboard can generate a pair for you. You download
the private key once; it is not stored anywhere.

What happens on the wire: `ssh` runs `openssl s_client` as its proxy command.
That opens TLS to the gateway on port 2222 with the pod's name as SNI, the
gateway terminates TLS and forwards the stream to that pod's sshd, and SSH
runs end to end inside it. The TLS hop only steers the connection. The pod is
authenticated by its **host certificate** (your client trusts the podforge
host CA through one `@cert-authority` line, so there is no
trust-on-first-use prompt), and you are authenticated by your **client
certificate**.

Inside a pod:

- You are `dev`, without sudo. `$HOME` is a persistent volume; the rest of the
  filesystem is read-only apart from `/tmp`.
- Port 8080 is published at `https://<pod>.<domain>`. A placeholder page
  occupies it until you run `podforge-welcome stop` and start your own server
  on `0.0.0.0:8080`.
- To add tools, build your own image: `docker build --build-arg
  EXTRA_PACKAGES="build-essential golang" images/devbox`, or `FROM` the devbox
  image, then allow it with `workspaces.allowedImages`.

## How the SSH certificates work

There are two certificate authorities, both ed25519 keys in the Secret
`podforge-ssh-ca`, which is mounted into the signer sidecar only:

- the **user CA** signs client certificates;
- the **host CA** signs each workspace's host key.

Their public halves are published in the ConfigMap `podforge-ssh-ca-public`.
That is all a client needs (`pf-ssh` builds its `known_hosts` line from it),
so nothing outside the signer reads the private keys.

A pod's sshd accepts a login only if **both** hold:

1. the certificate is signed by the user CA (`TrustedUserCAKeys`), and
2. one of its principals is listed in the workspace's
   `authorized_principals` file (`AuthorizedPrincipalsFile`).

Every certificate carries exactly one principal that is unique to it
(`podforge-cert-<id>`). So:

- **Assign** = the provisioner adds that line to the workspace's trust
  ConfigMap, which is mounted into its pods.
- **Unassign / revoke** = the line is removed. sshd reads the file on every
  login, so nothing restarts. The provisioner also nudges the kubelet so the
  mounted copy is refreshed within seconds (left alone, the kubelet can take
  a minute or more).
- **Expiry** needs no action at all: the certificate stops verifying.
- A new workspace authorises nobody. Plain public keys and passwords are never
  accepted.

Certificates grant a terminal and port forwarding; agent forwarding only when
you tick it. sshd logs the certificate id and serial of each login
(`kubectl logs <pod>`), and the signer and provisioner log every issue,
assignment and revocation as JSON lines with `"audit":true`.

Sessions that are already open stay open when a certificate is revoked; they
end when the pod restarts or the user disconnects.

## Configuration

`config.env` (copy `config.env.example`) sets the cluster name, the domain,
the two local ports, the Istio version and where its charts are downloaded
from. Environment variables win over the file: `HTTPS_PORT=9443 make up`.

Everything else is a Helm value in [`charts/podforge/values.yaml`](charts/podforge/values.yaml):
resource limits and defaults for workspaces, how many replicas and workspaces
are allowed, the image allow-list, certificate lifetimes, the quota and
network policy of the workspaces namespace. Pass overrides through
`HELM_EXTRA_ARGS` in `config.env`:

```bash
HELM_EXTRA_ARGS=--set workspaces.maxReplicas=3 --set ssh.defaultUserCertTTL=4h
```

The chart validates its values (`values.schema.json`), and the provisioner
rejects configuration keys it does not know, so a typo fails loudly at install
time instead of being ignored.

| Changing | Do |
|---|---|
| Helm values, code, images | `make up` (or just `make images deploy`) |
| `BASE_DOMAIN` | `make up`: a new certificate is issued and all routes are re-rendered |
| `HTTPS_PORT`, `SSH_PORT`, `CLUSTER_NAME` | `make down && make up`: kind fixes port mappings at creation |

The API behind the dashboard is plain JSON under `/api/v1/`
(`workspaces`, `volumes`, `certificates`, `session`, `meta`).
`scripts/smoke-test.sh` is a worked example of driving it with curl.

## Replacing keys and tokens

`make secrets` creates what is missing and never overwrites, so replacing
something means deleting it first. `K` below stands for
`kubectl --context kind-podforge -n podforge-system`.

| To replace | Do | Effect |
|---|---|---|
| Admin token and session key | `K delete secret podforge-auth`, then `make secrets` and `K rollout restart deploy/podforge` | Everyone is signed out; `make token` shows the new token. |
| SSH CAs | `K delete secret podforge-ssh-ca`, then `make secrets` and `K rollout restart deploy/podforge` | Every workspace gets a host certificate from the new CA (its pods restart once) and trusts the new user CA. `pf-ssh` picks up the new host CA by itself. Client certificates issued before stop working: revoke them in the dashboard and issue new ones. |
| Gateway certificate | Nothing: `make up` renews it 30 days before it expires. To force it, delete `.podforge/tls/tls.crt` and run `make secrets`. | The CA you may have trusted stays the same. |

## Security practices in this project

| Area | Practice |
|---|---|
| Least privilege | Three containers with disjoint secrets (table above). The provisioner's Role is namespaced to the workspaces namespace and lists exactly the verbs it uses; `hack/validate.py` fails if the code and the Role drift apart. |
| Pod hardening | Both namespaces enforce the *restricted* Pod Security Standard. Every container runs as non-root with a read-only root filesystem, no capabilities, no privilege escalation and the default seccomp profile. Dev pods get no service account token. |
| Network | The gateway is published on `127.0.0.1` only. NetworkPolicies allow the control pod and the dev pods to be reached only from the gateway. Dev pods can connect to DNS and the internet, but not to private address ranges: other workspaces, the control pod, the nodes and, by default, your LAN (`workspaces.networkPolicy.egressDenyCIDRs`). |
| SSH | Certificates only, short-lived by default (8 h), default-deny per workspace, separate user and host CAs, host certificates instead of trust-on-first-use, no host keys baked into the image, modern key exchange and ciphers only. |
| Dashboard | Session cookie is `HttpOnly`, `Secure`, `SameSite=Strict` with the `__Host-` prefix. State-changing requests need a custom header and pass Fetch-Metadata and Origin checks. A strict Content-Security-Policy; no inline script or style and no third-party assets (fonts and CSS are built into the image). Sign-in attempts are rate limited. |
| TLS | TLS 1.2+ at the gateway. The built-in local CA is name-constrained to your domain, so trusting it cannot be used to impersonate other sites (mkcert's CA, used when mkcert is installed, has no such limit; `USE_MKCERT=no` avoids it). |
| Guard rails | ResourceQuota and LimitRange on the workspaces namespace; limits on replicas, sizes and workspace count; an image allow-list; mount paths over system directories are refused. |
| Secrets | Generated on first install, never overwritten, and handed to `kubectl` in files rather than on command lines. The SSH CA private keys exist only in the cluster; the key of the local TLS CA stays in `.podforge/tls/` (readable by you only) so the certificate can be renewed. `make up` does not print the admin token. |
| Supply chain | The Go code uses the standard library only (no third-party modules). The dashboard/provisioner image is distroless (no shell); the signer image is Ubuntu with only the OpenSSH client added. `kubectl` and `helm` are always called with the kind cluster's context, never the current one. |
| Operations | Idempotent scripts, validated settings (`config.env` is parsed, not executed; unknown keys are errors), content-hashed image tags (unchanged code does not restart anything), structured JSON logs with audit events, health probes on every container. |

## What is deliberately simple

This is a development setup. Before using the ideas beyond a personal cluster:

- **One admin token** guards the dashboard. Put real identity in front
  (oauth2-proxy, or an Istio `RequestAuthentication` + `AuthorizationPolicy`).
- **Pod web pages are not authenticated.** Anyone who can reach the gateway
  can open `https://<pod>.<domain>`. On kind that is only your machine.
- **The CA keys are a Kubernetes Secret.** Use a KMS/HSM-backed signer (or
  Vault / step-ca) and encryption at rest for anything shared.
- **Dev pods are outside the mesh**, so gateway-to-pod traffic is plain TCP
  inside the node (SSH is encrypted end to end regardless). Istio ambient mode
  would add mTLS without sidecars.
- **One replica** of the control pod; the provisioner is a single writer.
- **Base images are referenced by tag.** Pin digests for reproducible builds.
- **No sudo in dev pods.** Tools belong in the image.
- Renewing a workspace's host certificate (30 days before it expires, yearly
  by default) restarts its pods, because sshd reads the certificate at start.

## Working on podforge

No cluster is needed for most changes.

```bash
make dev             # dashboard + provisioner + signer against a simulated cluster
                     # http://127.0.0.1:8080, token: podforge-dev-token
make test            # Go unit tests (race detector on)
make test-ssh        # runs the dev pod's sshd for real and tries certificate logins
make e2e-containers  # runs the built images under pod-like restrictions with plain
                     # Docker, then scripts/smoke-test.sh against them
make e2e-ui          # clicks through the whole dashboard in a headless browser
make lint            # shellcheck, go vet, helm lint
make validate        # chart + run-time objects against Kubernetes and Istio schemas,
                     # RBAC coverage and Pod Security (see hack/validate.py)
```

`make dev` needs Go, Node and `ssh-keygen`. The simulated cluster
(`src/internal/kube/fake`) implements just enough of the Kubernetes API,
including pods that start, fail and roll, to exercise the real provisioner.
`make test-ssh` needs an OpenSSH server installed, `make e2e-ui` Python
Playwright and Chrome, `make validate` Helm and
`pip install kubernetes-validate jsonschema pyyaml` (add
`ISTIO_CRDS=<path to Istio's crd-all.gen.yaml>` to check the Istio objects
against their schemas too).

What these tests cannot show is the behaviour of a real cluster: the
kubelet, kind's networking and Istio's gateway. `make smoke` is the test for
that.

## Troubleshooting

**The browser cannot open `podforge.localhost`.** Safari (and some tools) do
not resolve `*.localhost`. Use Chrome, Edge or Firefox, or pick a wildcard DNS
name that points at 127.0.0.1, for example
`BASE_DOMAIN=podforge.127.0.0.1.nip.io` in `config.env`, then `make up`.

**Certificate warning in the browser.** Expected until you trust the local CA:
`make trust-ca`. If you use [mkcert](https://github.com/FiloSottile/mkcert),
the scripts pick it up automatically.

**`make up` says a port is in use.** Set `HTTPS_PORT` / `SSH_PORT` in
`config.env`.

**`make up` stops while downloading the Istio charts.** Helm's own message,
printed just above the error, says why. The charts come from
`https://blob.istio.io/istio-release/charts`, and from Istio's OCI registry
`ghcr.io/istio/release/charts` if that fails; a firewall or proxy has to let
one of the two through. `ISTIO_CHARTS_REPO` in `config.env` can point at a
mirror instead. (Istio's former chart location on Google Cloud Storage is
being shut down in December 2026 and never had the charts for Istio 1.31 or
later.)

**The control pod does not become ready.** `make status`, then
`kubectl --context kind-podforge -n podforge-system logs deploy/podforge --all-containers`.
The pod cannot start without its secrets (`make secrets` creates them); the
provisioner reports configuration errors on its first log line.

**A workspace stays in Starting or Pending.** The Status column shows the
reason Kubernetes gives (image pull error, quota exceeded, unschedulable).
`kubectl --context kind-podforge -n podforge-workspaces describe pod <pod>`
has the details.

**`Permission denied (publickey)`.** The certificate is not assigned to that
workspace, has expired, or is not next to the key as `<key>-cert.pub`. Check
it with `ssh-keygen -L -f ~/.ssh/id_ed25519-cert.pub`.

**`Connection closed` before the SSH banner.** Run with
`PF_SSH_DEBUG=1 scripts/pf-ssh <pod>` to see the TLS hop. Usual causes: the
pod is not running, or the name is misspelled (the gateway has no route for
it).

**A revoked certificate still works.** New logins are normally refused within
seconds; a slow kubelet can take a minute or two to refresh the mounted file.
Sessions that were already open are not cut.

## Repository layout

```
charts/podforge/      Helm chart: control pod, RBAC, gateway, policies, namespace
deploy/kind/          kind cluster template (port mappings)
deploy/istio/         values for the istiod and gateway charts
images/control/       Dockerfile for the control and signer images
images/devbox/        dev pod image: sshd_config, entrypoint, welcome page
scripts/              up/down/status, one script per install step, pf-ssh, smoke test
src/                  Go module (standard library only)
  cmd/dashboard       static UI server and /api proxy
  cmd/provisioner     the provisioning sidecar
  cmd/signer          the SSH certificate authority sidecar
  cmd/devstack        everything in one process for local development
  internal/kube       minimal Kubernetes REST client, and an in-memory fake
  internal/provisioner, internal/signer, internal/dashboard
web/                  dashboard: HTML, Tailwind CSS, vanilla JavaScript
hack/                 tests and validation that need no cluster
docs/                 the screenshot above
```

Your install is up: the gateway, Istio and the podforge control pod are all running. `demo-0` was only my example name, and no pod exists until you create a workspace.

**Start a pod**

1. Run `make token` and copy the token.
2. Open `https://podforge.localhost:8443` in Chrome or Firefox (Safari cannot open `.localhost` names). Accept the certificate warning and sign in; `make trust-ca` shows how to stop the warnings.
3. Click **Create workspace**, name it `demo`, and create it. Pod `demo-0` starts; raise **Pods** in that dialog for more.

**Reach it**

No port forward is needed for the usual cases: kind already publishes the gateway on your Mac, and the gateway routes to every pod by name.

- **Web page:** `https://demo-0.podforge.localhost:8443`
- **Shell:** in the dashboard, go to **SSH certificates**, click **Issue certificate**, follow the commands it shows, then run `scripts/pf-ssh demo-0`.
- **Any other port:** `kubectl --context kind-podforge -n podforge-workspaces port-forward pod/demo-0 3000:3000`
- **Everything that is running:** `make status`

`make smoke` checks the whole path for you; it creates and deletes a temporary workspace.

By "local desktop", do you mean this Mac, or a different computer on your network? The second needs extra setup.