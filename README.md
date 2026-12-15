# podforge

Dev pods on Kubernetes that you create from a web dashboard and log in to over
SSH with short-lived certificates, behind an Istio HTTPS gateway. One command
sets everything up on a local [kind](https://kind.sigs.k8s.io) cluster; the
same installer puts it on a cluster you already have (AKS, EKS, GKE,
on-premises).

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
make up        # local: create a kind cluster, then install everything on it
make deploy    # install on the cluster that config.env names (AKS, EKS, ...)
make token     # admin token for the dashboard
make smoke     # end-to-end check through the gateway
```

On kind, open <https://podforge.localhost:8443> afterwards.

> **A second way to build and install is in [`platform/`](platform/README.md):**
> images built with Podman on a Red Hat Enterprise Linux 9 compatible base,
> installation with Helm alone (no `kubectl`, `openssl` or `ssh-keygen` on
> your machine: keys and certificates are made inside the cluster), one
> script and one Helm release per service, and the same as Terraform. It was
> added next to what this page describes, which is unchanged. A cluster is
> installed one way or the other, not both.

![The podforge dashboard: a table of workspaces with their pods, status and actions](docs/dashboard.png)

*The dashboard, here with the sample data of `make dev`.*

> **Status.** Every part has tests that run without a cluster (see
> [Working on podforge](#working-on-podforge)). The local path has run for
> real: kind with Istio 1.32 and Helm 4 on macOS, up to an SSH connection
> through the gateway. Installing on other clusters has only been run
> against stand-ins for `kubectl`, `helm` and `docker`, **not yet on AKS,
> EKS or any other cloud**. `make smoke` is the check for a real cluster: it
> walks the whole path and names the step that fails.

## Contents

- [How it fits together](#how-it-fits-together)
- [Prerequisites](#prerequisites)
- [Quick start on your machine (kind)](#quick-start-on-your-machine-kind)
- [Deploying on AKS, EKS or another cluster](#deploying-on-aks-eks-or-another-cluster)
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

Creating a cluster and installing on a cluster are two separate things:

| Directory | What it does | Specific to |
|---|---|---|
| [`cluster/kind/`](cluster/kind) | creates and deletes a local kind cluster | kind |
| [`deploy/`](deploy) | installs Istio, the secrets, the images and the Helm release on the cluster of one kubectl context; removes them again | nothing: any Kubernetes cluster |
| [`scripts/`](scripts) | day-to-day tools for an installation: SSH, status, token, smoke test | nothing |

`make up` is `cluster/kind/create.sh` followed by `deploy/install.sh`.
`make deploy` is `deploy/install.sh` alone.

```mermaid
flowchart LR
  you(["browser / ssh"])

  subgraph cluster["Kubernetes cluster"]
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

  you -->|"HTTPS"| gw
  you -->|"SSH inside TLS, routed by server name"| gw
```

How the two arrows on the left reach the gateway is the only thing that
differs between clusters: kind publishes two ports on `127.0.0.1`, a cloud
puts a load balancer in front.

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
| Docker | running; it builds the three images |
| kubectl | |
| [Helm](https://helm.sh/docs/intro/install/) | 3.8+ or 4 |
| openssl, ssh, ssh-keygen | present on macOS, Linux and WSL |
| curl | only for `make smoke` |
| [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) | only for the local cluster. v0.28 or newer: its node image has Kubernetes 1.33+, the oldest version Istio 1.32 supports. Give Docker at least 4 GB of memory. |

For a cluster of your own you also need a kubectl context with administrator
rights on it and a container registry it can pull from; see
[Deploying on AKS, EKS or another cluster](#deploying-on-aks-eks-or-another-cluster).

Chrome, Edge and Firefox resolve `*.localhost` to your machine without any
setup. Safari does not; see [Troubleshooting](#troubleshooting).

## Quick start on your machine (kind)

```bash
make up
```

This creates the kind cluster (`cluster/kind/create.sh`) and installs on it
(`deploy/install.sh`): Istio 1.32 from its Helm charts, the secrets, three
images that are built and loaded into kind, and the chart. The first run takes
a few minutes, mostly image pulls. Re-running it is safe and is also how you
apply changes. The Istio charts are downloaded once, into `.podforge/charts`;
your own `helm repo` list is not used or changed.

1. Open <https://podforge.localhost:8443> and sign in with the token that
   `make token` prints. The browser warns about the certificate until you
   trust the local CA: `make trust-ca` shows how.
2. **Create workspace**. Give it a name such as `demo`. Its pod `demo-0`
   appears as a bar that turns from straw (starting) to blue (ready). Click a
   free position in the row of bars to scale to that many pods.
3. Open the workspace row and choose **Open web page** to see
   `https://demo-0.podforge.localhost:8443`, served from inside the pod.
4. Set up SSH: [Connecting over SSH](#connecting-over-ssh).

`make smoke` runs all of this (and an SSH login) by itself and cleans up.
`make status` shows what is running. `make down` deletes the cluster.

## Deploying on AKS, EKS or another cluster

Nothing in `deploy/` creates a cluster or knows about kind. Create the cluster
with whatever you use for that (`az aks create`, `eksctl`, Terraform ...),
make sure `kubectl` has a context for it, and name that context in
`config.env`. Every script then acts on that context and no other, whatever
your current context is.

### What the cluster needs

| Need | Why | If it is missing |
|---|---|---|
| Kubernetes 1.29 or newer | native sidecar containers | the preflight stops |
| A Kubernetes version your Istio supports | Istio 1.32, the default, supports 1.33 to 1.37 | the preflight warns; set `ISTIO_VERSION` to a release that [supports your version](https://istio.io/latest/docs/releases/supported-releases/) |
| A network plugin that **enforces NetworkPolicies** | they are what keeps dev pods away from each other, from the control pod and from the cluster's network | nothing fails, the pods are just not isolated. `make smoke` detects it. |
| A default StorageClass, or one you name | every dev pod has a home volume | the preflight warns; workspaces would stay Pending |
| Load balancers (`Service` of type `LoadBalancer`) | the ingress gateway | `GATEWAY_SERVICE_TYPE=NodePort` |
| A registry the cluster can pull from | the three images | the preflight stops |
| A DNS name you control | `BASE_DOMAIN` and two wildcards under it | until DNS exists: `EXTERNAL_HOST=<address> make smoke` |

### Settings

`config.env` (copy `config.env.example`; it explains every setting):

```bash
PODFORGE_CONTEXT=my-cluster            # a name from: kubectl config get-contexts
BASE_DOMAIN=pf.example.com
IMAGE_REGISTRY=myregistry.azurecr.io   # or ghcr.io/you, <account>.dkr.ecr.<region>.amazonaws.com ...
GATEWAY_SOURCE_RANGES=203.0.113.7/32   # who may connect to the load balancer
```

`GATEWAY_SOURCE_RANGES` is required, because a cloud normally opens a load
balancer to the whole internet, the dev pods' web pages have no login of their
own and the dashboard only has a token. List your networks, separated by
commas; `0.0.0.0/0` allows everyone and has to be written out.

### Install

```bash
docker login myregistry.azurecr.io     # or: az acr login, aws ecr get-login-password ...
make deploy
```

`make deploy` runs the steps of `deploy/` in order. Each can be run on its own
and run again:

| Step | Script | What it does |
|---|---|---|
| `make preflight` | `deploy/00-preflight.sh` | checks tools, settings, the Kubernetes version, storage |
| `make istio` | `deploy/10-istio.sh` | Istio and one ingress gateway behind a load balancer with the ports `HTTPS_PORT` (443) and `SSH_PORT` (2222) |
| `make secrets` | `deploy/20-secrets.sh` | the gateway's certificate, the two SSH CAs, the admin token; never overwrites |
| `make images` | `deploy/30-images.sh` | builds the images for the architecture of the cluster's nodes and pushes them to `IMAGE_REGISTRY` |
| `make release` | `deploy/40-podforge.sh` | `helm upgrade --install podforge` |

At the end it prints the load balancer's address. Point three DNS records at
it (an A record for an IP address, a CNAME or alias for a host name):

```
pf.example.com
*.pf.example.com
*.ssh.pf.example.com
```

Then `make token`, open `https://pf.example.com`, and run **`make smoke`**.
On a cluster you have not used before, do not skip it: besides the whole path
from the browser to an SSH login it checks, from inside a dev pod, that the
cluster really enforces the NetworkPolicies.

### Notes per provider

These are the places where clouds differ. The commands are the providers'
own; check their documentation for the current form.

**AKS**

- Context: `az aks get-credentials --resource-group <rg> --name <cluster>`.
- Registry: `az acr login --name <registry>` to push;
  `az aks update --resource-group <rg> --name <cluster> --attach-acr <registry>`
  lets the nodes pull.
- NetworkPolicies are only enforced if the cluster has a network policy
  engine (Cilium or Calico), which is chosen when the cluster is created or
  updated.

**EKS**

- Context: `aws eks update-kubeconfig --name <cluster> --region <region>`. The
  context is the cluster's ARN; put it into `PODFORGE_CONTEXT` as it is.
- Registry: create the repositories `podforge-control`, `podforge-signer` and
  `podforge-devbox` in ECR, then
  `aws ecr get-login-password --region <region> | docker login --username AWS --password-stdin <account>.dkr.ecr.<region>.amazonaws.com`.
  Nodes pull through their node role.
- NetworkPolicies: the VPC CNI does not enforce them until you turn that on:
  `aws eks update-addon --cluster-name <cluster> --addon-name vpc-cni --configuration-values '{"enableNetworkPolicy":"true"}'`.
- Storage: clusters created with Kubernetes 1.30 or newer have no default
  StorageClass. Install the EBS CSI driver add-on and name a class:
  `HELM_EXTRA_ARGS=--set workspaces.storageClassName=<class>`.
- Load balancer: `deploy/istio/gateway-loadbalancer-values.yaml` has the
  annotations for a Network Load Balancer, commented out.

**Others**

- A private cluster has to let its control plane reach Istio's injection
  webhook (TCP 15017 on the nodes); see [Troubleshooting](#troubleshooting).
- A cluster with a node-local DNS cache, or with DNS pods that are not
  labelled `k8s-app=kube-dns` in `kube-system`, needs a rule of its own for
  the dev pods' DNS: `workspaces.networkPolicy.extraEgress` in
  [`values.yaml`](charts/podforge/values.yaml) has an example.
- No load balancers: `GATEWAY_SERVICE_TYPE=NodePort` publishes the gateway on
  the node ports 30443 and 32222 of every node; set `EXTERNAL_HOST` to a node
  (or to what forwards to the nodes).
- OpenShift is not supported as it is: the pods ask for fixed user IDs.

### A certificate from a public CA

By default (`GATEWAY_TLS=generate`) the gateway's certificate comes from a
local CA on the machine that ran the installer. That is fine for trying things
out; everybody else gets a browser warning. For real use, bring your own:

1. Set `GATEWAY_TLS=existing` in `config.env`.
2. Put a `kubernetes.io/tls` secret named `podforge-gateway-tls` into the
   gateway's namespace (`istio-ingress`), for the names `BASE_DOMAIN`,
   `*.BASE_DOMAIN` and `*.ssh.BASE_DOMAIN`. Wildcards need a DNS challenge.
   With [cert-manager](https://cert-manager.io) and an issuer of yours:

   ```yaml
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata:
     name: podforge-gateway
     namespace: istio-ingress
   spec:
     secretName: podforge-gateway-tls
     dnsNames: ["pf.example.com", "*.pf.example.com", "*.ssh.pf.example.com"]
     issuerRef: {kind: ClusterIssuer, name: <your DNS-01 issuer>}
   ```

   The namespace exists after `make preflight istio`.
3. `make deploy`. With a real domain, also turn on HSTS:
   `HELM_EXTRA_ARGS=--set dashboard.hsts=true`.

### Private registries

The cluster has to be allowed to pull the images. On AKS with ACR and on EKS
with ECR that is a permission of the nodes (see above) and needs nothing here.
Any other private registry needs a pull secret, in both namespaces, because
the control pod and the dev pods pull from it:

```bash
K="kubectl --context my-cluster"
$K create namespace podforge-system
$K -n podforge-system create secret docker-registry podforge-pull \
  --docker-server=ghcr.io --docker-username=<you> --docker-password=<a token that can only pull>
# config.env:  HELM_EXTRA_ARGS=--set images.pullSecrets={podforge-pull}
make deploy
# The workspaces namespace exists now; the secret is needed before the first workspace.
$K -n podforge-workspaces create secret docker-registry podforge-pull \
  --docker-server=ghcr.io --docker-username=<you> --docker-password=<the same token>
```

### A cluster that already has Istio

The installer does not put a second Istio next to one it did not install; it
stops and says so. To use the Istio that is there, set `INSTALL_ISTIO=no` and
tell podforge about your ingress gateway:

| What | Where |
|---|---|
| The namespace of the gateway pods (the TLS secret goes there) | `GATEWAY_NAMESPACE` |
| The labels of the gateway pods, if not `istio: ingressgateway` | `gateway.selector`, in a values file passed with `HELM_EXTRA_ARGS=-f my-values.yaml` |
| Its Service publishes `HTTPS_PORT` and `SSH_PORT` | yours to arrange; both carry TLS that the gateway terminates |

Istio has to serve the `networking.istio.io/v1` API (Istio 1.22 or newer).

### Several clusters from one checkout

What belongs to one cluster on your machine (the local CA of its gateway, the
tag of its images, its SSH host CA line) is kept apart per context in
`.podforge/`, so the kind cluster and a cloud cluster do not get in each
other's way. Keep one settings file per cluster and name it:

```bash
export PODFORGE_CONFIG=$PWD/config.aks.env   # for this shell; unset it to use config.env again
make deploy
```

### Removing it

```bash
make undeploy                                  # the release only; workspaces, volumes, secrets and Istio stay
deploy/uninstall.sh --purge <context>          # also every workspace, volume and secret
deploy/uninstall.sh --purge <context> --istio  # and the Istio releases the installer made
```

`--purge` wants the context typed out, as a guard against cleaning the wrong
cluster. On kind, `make down` deletes the whole cluster instead.

## Connecting over SSH

1. In the dashboard open **SSH certificates > Issue certificate**. Paste your
   public key (`~/.ssh/id_ed25519.pub`), tick the workspaces it may enter and
   choose how long it is valid.
2. Download the certificate and save it next to your key with `-cert.pub`
   appended, for example `~/.ssh/id_ed25519-cert.pub`.
3. Connect, in one of two ways.

   From this checkout (it needs `kubectl` access to the cluster):

   ```bash
   scripts/pf-ssh demo-0                 # shell in pod demo-0
   scripts/pf-ssh demo-0 -- uname -a     # run a command
   scripts/pf-ssh -i ~/.ssh/other demo-1
   scripts/pf-ssh demo-0 -- -N -L 3000:localhost:3000   # forward a port of the pod
   ```

   From any machine, with plain `ssh`, `scp`, `rsync` or an editor's
   Remote-SSH: open **SSH certificates > Set up your SSH client** in the
   dashboard, copy the commands shown there and paste them into a terminal
   once. They write the host certificate authority to
   `~/.ssh/known_hosts_podforge` and add one `Host` block to `~/.ssh/config`.
   After that:

   ```bash
   ssh demo-0.ssh.podforge.localhost
   ```

If you have no key, the dashboard can generate a pair for you. You download
the private key once; it is not stored anywhere.

What happens on the wire: `ssh` runs `openssl s_client` as its proxy command.
That opens TLS to the gateway's SSH port with the pod's name as SNI, the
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

`config.env` (copy `config.env.example`) holds the settings of the scripts.
It is read as data, not executed; an unknown name is an error. Environment
variables win over the file: `HTTPS_PORT=9443 make up`.

| Setting | Default | Meaning |
|---|---|---|
| `PODFORGE_CONTEXT` | empty: the local kind cluster | the kubectl context everything acts on |
| `CLUSTER_NAME` | `podforge` | name of the kind cluster (context `kind-<name>`) |
| `BASE_DOMAIN` | `podforge.localhost` | dashboard host name; pods get `<pod>.` and `<pod>.ssh.` under it |
| `EXTERNAL_HOST`, `HTTPS_PORT`, `SSH_PORT` | kind: `127.0.0.1`, 8443, 2222. Load balancer: `BASE_DOMAIN`, 443, 2222 | the address and ports users connect to |
| `GATEWAY_SERVICE_TYPE` | kind: `NodePort`, otherwise `LoadBalancer` | how the gateway is published |
| `GATEWAY_SOURCE_RANGES` | none; required with `LoadBalancer` | networks that may connect to the load balancer |
| `GATEWAY_TLS` | `generate` | `existing`: a certificate you manage |
| `USE_MKCERT` | `auto` | use mkcert for the generated certificate when it is installed |
| `GATEWAY_NAMESPACE` | `istio-ingress` | namespace of the gateway pods |
| `INSTALL_ISTIO` | `yes` | `no`: the cluster has Istio already |
| `ISTIO_VERSION`, `ISTIO_CHARTS_REPO` | `1.32.1`, Istio's chart repository | which Istio, and where its charts come from |
| `IMAGE_REGISTRY` | empty: load into kind | where the images are pushed |
| `IMAGE_PLATFORMS` | empty: what the nodes run on | platforms to build for |
| `KIND_NODE_IMAGE` | empty: the one of your kind version | pin the kind node image |
| `HELM_EXTRA_ARGS` | empty | more arguments for the podforge release |

Everything else is a Helm value in [`charts/podforge/values.yaml`](charts/podforge/values.yaml):
resource limits and defaults for workspaces, how many replicas and workspaces
are allowed, the image allow-list, the StorageClass, certificate lifetimes,
the quota and network policy of the workspaces namespace. Pass overrides
through `HELM_EXTRA_ARGS`:

```bash
HELM_EXTRA_ARGS=--set workspaces.maxReplicas=3 --set ssh.defaultUserCertTTL=4h
```

The chart validates its values (`values.schema.json`), and the provisioner
rejects configuration keys it does not know, so a typo fails loudly at install
time instead of being ignored.

| Changing | Do |
|---|---|
| Helm values, code, images | `make deploy` (or just `make images release`) |
| `BASE_DOMAIN` | `make deploy`: a new certificate is issued (`GATEWAY_TLS=generate`) and all routes are re-rendered |
| `HTTPS_PORT`, `SSH_PORT`, `CLUSTER_NAME` on kind | `make down && make up`: kind fixes port mappings at creation |
| `HTTPS_PORT`, `SSH_PORT`, `GATEWAY_SOURCE_RANGES` of a load balancer | `make deploy` |

The API behind the dashboard is plain JSON under `/api/v1/`
(`workspaces`, `volumes`, `certificates`, `session`, `meta`).
`scripts/smoke-test.sh` is a worked example of driving it with curl.

## Replacing keys and tokens

`make secrets` creates what is missing and never overwrites, so replacing
something means deleting it first. `K` below stands for
`kubectl --context <context> -n podforge-system` (on kind the context is
`kind-podforge`).

| To replace | Do | Effect |
|---|---|---|
| Admin token and session key | `K delete secret podforge-auth`, then `make secrets` and `K rollout restart deploy/podforge` | Everyone is signed out; `make token` shows the new token. |
| SSH CAs | `K delete secret podforge-ssh-ca`, then `make secrets` and `K rollout restart deploy/podforge` | Every workspace gets a host certificate from the new CA (its pods restart once) and trusts the new user CA. `pf-ssh` picks up the new host CA by itself; machines set up from the dashboard run its setup commands again. Client certificates issued before stop working: revoke them in the dashboard and issue new ones. |
| Generated gateway certificate | Nothing: `make deploy` renews it 30 days before it expires. To force it, delete `tls.crt` from the cluster's directory in `.podforge/` and run `make secrets`. | The CA you may have trusted stays the same. |

## Security practices in this project

| Area | Practice |
|---|---|
| Least privilege | Three containers with disjoint secrets (table above). The provisioner's Role is namespaced to the workspaces namespace and lists exactly the verbs it uses; `hack/validate.py` fails if the code and the Role drift apart. |
| Pod hardening | Both namespaces enforce the *restricted* Pod Security Standard. Every container runs as non-root with a read-only root filesystem, no capabilities, no privilege escalation and the default seccomp profile. Dev pods get no service account token. |
| Network | On kind the gateway is published on `127.0.0.1` only. A load balancer accepts only the networks named in `GATEWAY_SOURCE_RANGES`; there is no default. NetworkPolicies allow the control pod and the dev pods to be reached only from the gateway. Dev pods can connect to DNS and the internet, but not to private address ranges (other workspaces, the control pod, the nodes, your LAN or VPC), link-local addresses (cloud metadata services) or carrier-grade NAT ranges (`workspaces.networkPolicy.egressDenyCIDRs`). All of this depends on a network plugin that enforces NetworkPolicies, which `make smoke` checks from inside a dev pod. |
| SSH | Certificates only, short-lived by default (8 h), default-deny per workspace, separate user and host CAs, host certificates instead of trust-on-first-use, no host keys baked into the image, modern key exchange and ciphers only. |
| Dashboard | Session cookie is `HttpOnly`, `Secure`, `SameSite=Strict` with the `__Host-` prefix. State-changing requests need a custom header and pass Fetch-Metadata and Origin checks. A strict Content-Security-Policy; no inline script or style and no third-party assets (fonts and CSS are built into the image). Sign-in attempts are rate limited. |
| TLS | TLS 1.2+ at the gateway. The built-in local CA is name-constrained to your domain, so trusting it cannot be used to impersonate other sites (mkcert's CA, used when mkcert is installed, has no such limit; `USE_MKCERT=no` avoids it). |
| Guard rails | ResourceQuota and LimitRange on the workspaces namespace; limits on replicas, sizes and workspace count; an image allow-list; mount paths over system directories are refused. |
| Secrets | Generated on first install, never overwritten, and handed to `kubectl` in files rather than on command lines. The SSH CA private keys exist only in the cluster; the key of the local TLS CA stays in `.podforge/` (readable by you only) so the certificate can be renewed. The installer does not print the admin token. |
| Which cluster | `kubectl` and `helm` are always called with one explicit context, `PODFORGE_CONTEXT` or the kind cluster's, never with whatever the current context happens to be; a `KUBE_CONTEXT` variable in your environment is ignored. The installer names the cluster before it changes anything, does not install over an Istio it did not install, and `--purge` needs the context typed out. |
| Supply chain | The Go code uses the standard library only (no third-party modules). The dashboard/provisioner image is distroless (no shell); the signer image is Ubuntu with only the OpenSSH client added. |
| Operations | Idempotent scripts, validated settings (`config.env` is parsed, not executed; unknown keys are errors), content-hashed image tags (unchanged code does not restart anything), structured JSON logs with audit events, health probes on every container. |

## What is deliberately simple

This is a development setup. Before using the ideas beyond a personal cluster:

- **One admin token** guards the dashboard. Put real identity in front
  (oauth2-proxy, or an Istio `RequestAuthentication` + `AuthorizationPolicy`).
- **Pod web pages are not authenticated.** Anyone who can reach the gateway
  can open `https://<pod>.<domain>`. On kind that is only your machine; behind
  a load balancer it is everyone inside `GATEWAY_SOURCE_RANGES`.
- **The CA keys are a Kubernetes Secret.** Use a KMS/HSM-backed signer (or
  Vault / step-ca) and encryption at rest for anything shared.
- **Dev pods are outside the mesh**, so gateway-to-pod traffic is plain TCP
  inside the cluster (SSH is encrypted end to end regardless). Istio ambient
  mode would add mTLS without sidecars.
- **One replica of everything**: the control pod (the provisioner is a single
  writer), and istiod and the gateway as the installer sets them up
  (`deploy/istio/`, sized for a laptop).
- **Images are built on the machine that runs the installer.** For a shared
  cluster build them in CI and deploy a tag: `IMAGE_TAG=<tag> make release`.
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
make validate-platform  # the same for the charts in platform/services, including the
                     # Roles of their two bootstrap jobs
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
kubelet, the network plugin, the cloud's load balancer and Istio's gateway.
`make smoke` is the test for that.

## Troubleshooting

**The browser cannot open `podforge.localhost`.** Safari (and some tools) do
not resolve `*.localhost`. Use Chrome, Edge or Firefox, or pick a wildcard DNS
name that points at 127.0.0.1, for example
`BASE_DOMAIN=podforge.127.0.0.1.nip.io` in `config.env`, then `make up`.

**Certificate warning in the browser.** Expected until you trust the local CA:
`make trust-ca`. If you use [mkcert](https://github.com/FiloSottile/mkcert),
the scripts pick it up automatically. For a shared cluster see
[A certificate from a public CA](#a-certificate-from-a-public-ca).

**`make up` says a port is in use.** Set `HTTPS_PORT` / `SSH_PORT` in
`config.env`.

**The installer stops while downloading the Istio charts.** Helm's own
message, printed just above the error, says why. The charts come from
`https://blob.istio.io/istio-release/charts`, and from Istio's OCI registry
`ghcr.io/istio/release/charts` if that fails; a firewall or proxy has to let
one of the two through. `ISTIO_CHARTS_REPO` in `config.env` can point at a
mirror instead. (Istio's former chart location on Google Cloud Storage is
being shut down in December 2026 and never had the charts for Istio 1.31 or
later.)

**The ingress gateway does not become ready.** The installer prints its pods
and Service. `EXTERNAL-IP <pending>` means the cluster could not create the
load balancer; `kubectl describe service istio-ingressgateway -n istio-ingress`
says why (quota, subnet tags, no load balancer support at all, in which case
`GATEWAY_SERVICE_TYPE=NodePort`). A pod that cannot pull an image called
`auto` was not filled in by Istio's injection webhook: on a private cluster
the control plane has to be allowed to reach the nodes on TCP 15017.

**The control pod does not become ready.** `make status`, then
`kubectl --context <context> -n podforge-system logs deploy/podforge --all-containers`.
The pod cannot start without its secrets (`make secrets` creates them); the
provisioner reports configuration errors on its first log line.
`ImagePullBackOff` on a cluster of yours means it may not pull from
`IMAGE_REGISTRY` ([Private registries](#private-registries)), and
`exec format error` that the images were built for another architecture
(`IMAGE_PLATFORMS`).

**A workspace stays in Starting or Pending.** The Status column shows the
reason Kubernetes gives (image pull error, quota exceeded, unschedulable).
`kubectl --context <context> -n podforge-workspaces describe pod <pod>`
has the details. A volume claim that stays Pending has no StorageClass to
come from: `--set workspaces.storageClassName=<class>`. A shared volume of the
kind "one node at a time" cannot follow pods to several nodes; use storage
that supports "many nodes" for those.

**`make smoke` fails with "the pod can connect to the control pod".** The
cluster does not enforce NetworkPolicies, so nothing isolates the dev pods.
Turn that on in the cluster ([notes per provider](#notes-per-provider)) and
run it again.

**`make smoke` fails with "the pod cannot resolve names".** The dev pods'
network policy does not reach this cluster's DNS; add a rule with
`workspaces.networkPolicy.extraEgress`.

**`No ED25519 host key is known for <pod>.ssh.<domain> and you have requested
strict checking`.** This machine does not have the host certificate authority
yet. Use `scripts/pf-ssh <pod>`, or run the commands from **SSH certificates >
Set up your SSH client** in the dashboard once.

**`Permission denied (publickey)`.** The certificate is not assigned to that
workspace, has expired, or is not next to the key as `<key>-cert.pub`. Check
it with `ssh-keygen -L -f ~/.ssh/id_ed25519-cert.pub`.

**`Connection closed` before the SSH banner.** Run with
`PF_SSH_DEBUG=1 scripts/pf-ssh <pod>` to see the TLS hop. Usual causes: the
pod is not running, the name is misspelled (the gateway has no route for
it), or, behind a load balancer, your address is not in
`GATEWAY_SOURCE_RANGES`.

**A revoked certificate still works.** New logins are normally refused within
seconds; a slow kubelet can take a minute or two to refresh the mounted file.
Sessions that were already open are not cut.

## Repository layout

```
cluster/kind/         create and delete the local kind cluster (the only kind-specific part)
deploy/               install on any cluster: preflight, Istio, secrets, images, release; uninstall
deploy/istio/         values for the istiod and gateway charts
charts/podforge/      Helm chart: control pod, RBAC, gateway, policies, namespace
images/control/       Dockerfile for the control and signer images
images/devbox/        dev pod image: sshd_config, entrypoint, welcome page
scripts/              tools for a running installation: pf-ssh, smoke test, status, token;
                      lib.sh holds the settings every script shares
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
config.env.example    every setting of the scripts, explained
platform/             the second way to build and install (its own README):
  images/             Containerfiles for RHEL 9 compatible bases, built with Podman
  cluster/kind/       create and delete the kind cluster
  services/           six services, each a folder with one Helm-only install script
  charts/namespace/   chart for one labelled namespace
  terraform/          the same Helm releases as Terraform resources
```

Shared by both ways: `src/cmd/bootstrap` (the program that makes keys and
the gateway certificate inside the cluster, used by `platform/`), `scripts/`
and `config.env`.
