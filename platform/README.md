# podforge with Podman, Helm and nothing else

This folder is a second way to build and install podforge. It was added next
to the first one; nothing in `cluster/`, `deploy/`, `charts/` or `images/`
was removed, and those keep working as before.

What is different here:

- **Images** are built with **Podman** on a **Red Hat Enterprise Linux 9
  compatible base** (Red Hat's UBI 9 by default; AlmaLinux or Rocky Linux if
  you prefer).
- **Creating a cluster is separate** from installing on one
  (`cluster/kind/` here, and it is optional).
- **Installing is Helm only.** No `kubectl`, `openssl` or `ssh-keygen` runs
  on your machine: keys, the admin token and the gateway's certificate are
  made inside the cluster.
- **One service, one folder, one script, one Helm release**, each in the
  namespace it belongs to, installed in dependency order.
- **Terraform** can install the same releases instead of the scripts.

> **Status: written and checked without a cluster.** The commands below were
> exercised against stand-ins for `helm`, `podman` and `kind`, and the charts
> against Kubernetes and Istio schemas; none of it has run against a real
> cluster, a real Helm or Terraform yet. [What was tested](#what-was-tested-and-what-was-not)
> says exactly what. `scripts/smoke-test.sh` is the check on a real cluster.

## Contents

- [The whole thing on one page](#the-whole-thing-on-one-page)
- [What you need](#what-you-need)
- [Quick start: a local kind cluster](#quick-start-a-local-kind-cluster)
- [Step 1: a cluster](#step-1-a-cluster)
- [Step 2: the images](#step-2-the-images)
- [Step 3: the services, one by one](#step-3-the-services-one-by-one)
- [Step 4: using it](#step-4-using-it)
- [Any other cluster (AKS, EKS, on-premises)](#any-other-cluster-aks-eks-on-premises)
- [Terraform](#terraform)
- [Changing, upgrading, removing](#changing-upgrading-removing)
- [Switching a cluster from deploy/](#switching-a-cluster-from-deploy)
- [How this differs from cluster/ and deploy/](#how-this-differs-from-cluster-and-deploy)
- [Troubleshooting](#troubleshooting)
- [What was tested and what was not](#what-was-tested-and-what-was-not)
- [Files in this folder](#files-in-this-folder)

## The whole thing on one page

```
 your machine                                   the cluster
 ------------                                   -----------
 1  cluster/kind/create.sh      (optional)      a Kubernetes cluster: kind here,
                                                or any cluster you already have

 2  images/build.sh             podman build    three images, on a RHEL 9 base
       --kind   load them into the kind cluster
       --push   push them to your registry

 3  services/install-all.sh     helm only       six services, in this order:

      10-istio-base            Istio's resource types          ns istio-system
            |
      20-istiod                Istio's control plane           ns istio-system
            |
      30-istio-ingress         the gateway: the way in         ns istio-ingress
            |
      40-gateway-tls           the gateway's certificate       ns istio-ingress
                                                               (made in the cluster)
      50-podforge-workspaces   the dev pods' namespace         ns podforge-workspaces
            |                  and its rules
      60-podforge-control      dashboard + provisioner         ns podforge-system
                               + certificate signer
                               (keys made in the cluster)

 4  scripts/token.sh, pf-ssh    kubectl         use it: sign in, create a
                                                workspace, ssh into its pod
```

Each numbered service is a folder under `services/` with an `install.sh`.
`install-all.sh` runs the six in order; each also runs on its own and
refuses to run before the service it builds on is installed.

| # | Folder | Helm release | Chart | Namespace | Needs |
|---|---|---|---|---|---|
| 10 | `10-istio-base` | `istio-base` | Istio's `base` | `istio-system` | nothing |
| 20 | `20-istiod` | `istiod` | Istio's `istiod` | `istio-system` | 10 |
| 30 | `30-istio-ingress` | `istio-ingressgateway` | Istio's `gateway` | `istio-ingress` | 20 |
| 40 | `40-gateway-tls` | `podforge-gateway-tls` | `40-gateway-tls/chart` | `istio-ingress` | 30, images |
| 50 | `50-podforge-workspaces` | `podforge-workspaces` | `50-podforge-workspaces/chart` | `podforge-workspaces` | nothing |
| 60 | `60-podforge-control` | `podforge` | `60-podforge-control/chart` | `podforge-system` | 30, 40, 50, images |

Six services, four namespaces. Two pairs share a namespace, and both for a
reason that cannot be configured away:

- **10 and 20** are two halves of one product. Istio's `base` chart installs
  a validation check that looks for istiod in the same namespace.
- **30 and 40**: Istio's gateway pods read their certificate from their own
  namespace only, so the certificate has to be made next to them.

Besides the six, each namespace is itself a small Helm release
(`ns-<namespace>`), so that Helm, and nothing else, creates and labels it.
That makes ten releases in all.

## What you need

| Tool | For | Notes |
|---|---|---|
| [Podman](https://podman.io/docs/installation) | building the images | 4.0 or newer. On macOS and Windows it runs in a small virtual machine: `podman machine init --memory 4096`, then `podman machine start` (6144 or more if the kind cluster is to run in Podman too). It can sit next to Docker; neither gets in the other's way. |
| [Helm](https://helm.sh/docs/intro/install/) | installing | Helm 4, or Helm 3.12 or newer. `ADOPT_NAMESPACES=yes` needs 3.17 or newer. |
| [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) | only for a local cluster | v0.28 or newer. It runs the cluster in Docker, or in Podman when Docker is not running. |
| kubectl, ssh, openssl, curl | only for the tools in `scripts/` that you use afterwards | reading the admin token, `pf-ssh`, the smoke test. Installing does not use them. |
| [Terraform](https://developer.hashicorp.com/terraform/install) or OpenTofu | only for `terraform/` | 1.6 or newer, with version 3 of the Helm provider |

Settings are read from `config.env` in the repository root, the same file
the older scripts use (`cp config.env.example config.env`; with no file at
all you get the local kind cluster). The settings that only this folder
reads are in the last section of `config.env.example`.

## Quick start: a local kind cluster

```bash
platform/cluster/kind/create.sh        # 1. a cluster
platform/images/build.sh --kind        # 2. build three images, load them into it
platform/services/install-all.sh       # 3. six services, with Helm
scripts/token.sh                       # 4. the admin token
```

Then open <https://podforge.localhost:8443> and sign in with the token.
(`make platform-cluster platform-images platform-install token` does the
same.)

If you still have the cluster that `make up` created, delete it first
(`cluster/kind/delete.sh`): it has the same name and uses the same ports,
and a cluster is installed either the old way or this way, not both (see
[Switching a cluster from deploy/](#switching-a-cluster-from-deploy)).

Every script can be run again at any time. A second run changes nothing
unless something is different, and that is also how changes are applied.

## Step 1: a cluster

```bash
platform/cluster/kind/create.sh
```

This is the only script that is about a particular kind of cluster. Skip it
for a cluster you already have.

What happens:

1. It checks that `kind` is there and finds a container runtime: Docker if
   it is running, otherwise Podman. (kind runs a whole Kubernetes node inside
   one container.) To choose yourself, set `KIND_EXPERIMENTAL_PROVIDER=podman`
   and keep it set for the later scripts that talk to kind, or they will not
   find the cluster.
2. It warns if the runtime has less than 4 GB of memory, which is too little
   for Kubernetes, Istio and a few dev pods.
3. It checks that the two ports on your machine are free, fills them into
   `cluster.yaml` and runs `kind create cluster`. The cluster publishes
   `127.0.0.1:8443` (HTTPS) and `127.0.0.1:2222` (SSH) and forwards them to
   two fixed ports of the cluster node, where the gateway of service 30 will
   listen. Nothing is published on your network, only on this machine.
4. `kind` writes a kubectl context called `kind-podforge` into your
   kubeconfig. That name is how every later script, and Helm, finds the
   cluster.

`platform/cluster/kind/delete.sh` deletes the cluster with everything in it.

## Step 2: the images

```bash
platform/images/build.sh           # build
platform/images/build.sh --kind    # build, then load into the kind cluster
platform/images/build.sh --push    # build, then push to IMAGE_REGISTRY
```

### What is built

| Image | Contains | Base image | Runs as |
|---|---|---|---|
| `podforge-control` | the `dashboard` and `provisioner` programs and the dashboard's web files | `ubi9/ubi-micro` (no package manager, no shell) | the control pod's main container and one sidecar |
| `podforge-signer` | the `signer` and `bootstrap` programs, and OpenSSH's `ssh-keygen` | `ubi9/ubi-minimal` plus the `openssh` package | the certificate-signing sidecar, and the two one-shot jobs |
| `podforge-devbox` | an SSH server, git, Python and a few everyday tools | `ubi9/ubi` | every dev pod |

The first two come from one file, `images/control/Containerfile`. It has
four stages:

1. **web**: in a Node.js image, build the dashboard's CSS and copy its
   static files together.
2. **build**: in a Go image, check the code (`go vet`) and compile four
   programs as static binaries, which need nothing from the image they run
   in. The module uses Go's standard library only, so nothing is downloaded.
3. **control**: copy two binaries and the web files onto the smallest base.
4. **signer**: install `openssh`, add a user entry for the unprivileged
   user (`ssh-keygen` refuses to run as a user that has no entry), copy the
   other two binaries.

Stages 1 and 2 are thrown away; only what they produce ends up in an image.
`images/devbox/Containerfile` is the third image. It uses the entrypoint,
the `sshd_config` and the helper scripts of the Ubuntu-based image in
`images/devbox/`; only the base and the package installation differ. Its
packages come in two groups: those a dev pod cannot work without (the build
fails if one is missing) and comfort (each one that the base's repositories
do not have is reported and skipped).

All three images run as an unprivileged user, and none needs a writable
root filesystem.

### The base images

The defaults are Red Hat's [Universal Base Images](https://catalog.redhat.com/software/base-images)
9, pulled from `registry.access.redhat.com`, which needs no login and no
subscription. Any RHEL 9 compatible image can take their place: set the
five `EL9_*` settings in `config.env`. For example, everything on AlmaLinux:

```bash
EL9_MICRO_IMAGE=docker.io/library/almalinux:9-minimal
EL9_MINIMAL_IMAGE=docker.io/library/almalinux:9-minimal
EL9_BASE_IMAGE=docker.io/library/almalinux:9
```

UBI's package repositories are a subset of RHEL's. If the devbox build says
a package you want was skipped, a full rebuild of RHEL as `EL9_BASE_IMAGE`
has it. More packages for the dev pods:
`EXTRA_PACKAGES="gcc golang" platform/images/build.sh`.

For builds that have to be repeatable, pin every base by digest
(`image@sha256:...`) instead of `:latest`.

### The tag

The tag is the first 12 characters of a hash of everything that goes into
the images (sources, Containerfiles, the names of the base images, the
platforms), followed by `-el9`. Unchanged inputs give the same tag, so
nothing is rebuilt and no pod restarts; any change gives a new one. The
script writes the tag to `.podforge/el9-image-tag`, where step 3 picks it
up. `IMAGE_TAG=v1.2.3` overrides it.

### Getting the images to the cluster

A cluster cannot see the images on your machine. One of two things gets
them there:

- **`--kind`**: each image is saved to an archive file (`podman save`) and
  loaded into the kind node (`kind load image-archive`). This works whether
  the cluster itself runs in Docker or in Podman. Without a registry the
  images are called `localhost/podforge-control` and so on, which is
  Podman's name for an image that only exists locally; the cluster then
  finds them under exactly that name and never tries to pull.
- **`--push`**: for every other cluster. Set `IMAGE_REGISTRY` (for example
  `quay.io/you` or `myregistry.azurecr.io`), log in (`podman login`), and
  the script pushes `<registry>/podforge-control`, `-signer` and `-devbox`.

**Architecture.** The images are built for your machine's processor unless
`IMAGE_PLATFORMS` says otherwise. An Apple Silicon laptop and x86 cloud
nodes need `IMAGE_PLATFORMS=linux/amd64`. Two platforms at once
(`linux/amd64,linux/arm64`) are built as one multi-platform image and need
`--push`. Building for a foreign architecture runs the package installation
in emulation: slower, and on Linux it needs `qemu-user-static` installed.

## Step 3: the services, one by one

```bash
platform/services/install-all.sh
```

or one at a time, for example `platform/services/20-istiod/install.sh`.

### How every service script works

Each `install.sh` does the same few things, and its first lines say what
this one installs and why:

1. Read `config.env` and work out which cluster (`PODFORGE_CONTEXT`; empty
   means `kind-podforge`). Every Helm command names that context
   explicitly, so the "current context" of your kubeconfig never decides
   where things go.
2. Check that Helm can reach the cluster.
3. Check that the release it builds on is installed (`helm status`). If
   not, it stops and names the script to run first.
4. Create its namespace, as the release `ns-<namespace>`.
5. `helm upgrade --install <release> <chart> --namespace <namespace> --wait`.
   `upgrade --install` installs the first time and upgrades every time
   after; `--wait` returns only when what was installed is running.

No script calls `kubectl`. Two things let you change what a service gets
without editing the shipped files:

- a file called `values.local.yaml` next to the script is passed to Helm
  after the shipped values, so yours win;
- anything on the script's command line is passed on to Helm:
  `platform/services/20-istiod/install.sh --set replicaCount=2`.

### Namespaces as releases

A chart cannot create the namespace it is installed into, and Helm's
`--create-namespace` cannot put labels on one. So each namespace comes from
a tiny chart, `charts/namespace`, which creates one `Namespace` with its
labels:

| Namespace | Pod Security level | Why |
|---|---|---|
| `podforge-system` | `restricted` | The API server refuses any pod here that does not run unprivileged. The control pod and its job qualify, so nothing weaker can be started next to the CA keys. |
| `podforge-workspaces` | `restricted` | The same for the dev pods. |
| `istio-system`, `istio-ingress` | none set | What Istio's own charts need is Istio's business and changes with its versions. |

Each namespace is marked `helm.sh/resource-policy: keep`: uninstalling its
release leaves the namespace, with the keys and volumes in it, in place.
Deleting one takes a deliberate step
([Changing, upgrading, removing](#changing-upgrading-removing)).

Helm refuses to take over a namespace that something else created. If
yours exist already (your platform team made them, say), set
`ADOPT_NAMESPACES=yes`: Helm then puts its ownership marks and podforge's
labels on them and touches nothing inside.

### 10: Istio base

Installs Istio's resource types: `Gateway`, `VirtualService` and a dozen
more. After this the cluster understands those words; nothing runs yet.
Everything else in Istio, and podforge's own routes, are written as objects
of these types.

Istio's charts are downloaded once per version into `.podforge/charts`
(`helm pull`) and installed from those files; your `helm repo` list is
neither used nor changed. If the chart repository cannot be reached, Istio's
second official location (an OCI registry) is tried.

### 20: istiod

Installs Istio's control plane and waits until it runs. istiod reads
`Gateway` and `VirtualService` objects and turns them into configuration for
the gateway pods, and hands those pods the certificate they serve. It
carries no traffic itself. `values.yaml` sizes it for a laptop; the file
says what to raise for a cluster people depend on.

### 30: Istio ingress gateway

Installs the way into the cluster: a Deployment of Envoy proxies and a
Service in front of it with two ports.

| Port | What comes in |
|---|---|
| `https` | the dashboard and every dev pod's web page |
| `tls-ssh` | SSH wrapped in TLS. The gateway picks the pod by the host name the client asks for. |

How the Service is published depends on `GATEWAY_SERVICE_TYPE`:

- `NodePort` (the default on kind): two fixed ports on the cluster node,
  which kind maps to `127.0.0.1`.
- `LoadBalancer` (the default elsewhere): a load balancer from the cloud, on
  `HTTPS_PORT` and `SSH_PORT`, open only to the networks in
  `GATEWAY_SOURCE_RANGES`. The script refuses to run without that setting:
  a load balancer is normally open to the whole internet, and the dev pods'
  web pages have no login of their own.

The gateway accepts nothing yet. Which host names it serves, and with which
certificate, is decided by the `Gateway` object of service 60.

It gets a namespace of its own so that the TLS key next to it cannot be read
by workloads in `istio-system`.

### 40: the gateway's certificate

This chart starts no long-running pod. It consists of a **Helm hook**: a
job that Helm runs once before every install and upgrade, and waits for.
The job runs the `bootstrap` program from the signer image and makes sure
these exist in `istio-ingress`:

| Object | Holds |
|---|---|
| Secret `podforge-gateway-ca` | a certificate authority (CA) of this cluster's own: key and certificate. The CA is restricted to names under `BASE_DOMAIN` (an X.509 name constraint), so even with its key nobody can issue a certificate for another site that a browser trusting this CA would accept. |
| ConfigMap `podforge-gateway-ca` | the CA's certificate without the key (`ca.crt`), for whoever wants to trust it |
| Secret `podforge-gateway-tls` | the gateway's certificate and key, signed by the CA, valid for `BASE_DOMAIN`, `*.BASE_DOMAIN` and `*.ssh.BASE_DOMAIN`, for 397 days |

What is there and still good is kept, so the certificate does not change
with every upgrade. It is replaced when fewer than 30 days are left and this
script runs: **run it again every few months**, or put it in a scheduled
pipeline. It changes nothing unless something is due.

For the time it runs, the job has a service account that may create Secrets
and ConfigMaps in this namespace and read and replace exactly those three
objects, by name. Account, permissions and job are removed again once it has
succeeded. If it fails they stay, so that the reason can be looked at, and
Helm prints the job's log (recent Helm versions).

`GATEWAY_TLS=existing` skips this service: see
[A certificate you bring](#a-certificate-you-bring).

### 50: podforge workspaces

Creates the namespace the dev pods will run in and gives it its rules. It
starts nothing.

| Object | What it does |
|---|---|
| Role and RoleBinding `podforge-provisioner` | what the control pod (service 60) may do here: create workspaces, volumes and routes. This namespace is the only place in the cluster where it may act; it has no permissions anywhere else, including its own namespace. |
| NetworkPolicy `podforge-workspaces` | dev pods accept connections from the gateway only. They can themselves reach DNS and public addresses only: not each other, not the control pod, not the nodes, not your private networks. |
| ResourceQuota `podforge-workspaces` | the most that all workspaces together can use |
| LimitRange `podforge-workspaces` | the most one container or volume can ask for, and what a container gets that asks for nothing |

A NetworkPolicy is carried out by the cluster's network plugin. Where the
plugin ignores them, the object is accepted and enforces nothing;
`scripts/smoke-test.sh` reports which of the two your cluster does.

### 60: podforge control

The last service, and the only podforge pod that runs all the time.

1. **Bootstrap job** (a Helm hook like the one in service 40). Before
   anything else of the chart it creates, unless they exist:

   | Object | Holds |
   |---|---|
   | Secret `podforge-ssh-ca` | two SSH certificate authorities: one signs the login certificates of users, one the host certificates of dev pods |
   | Secret `podforge-auth` | the dashboard's admin token and the key that signs session cookies |
   | ConfigMap `podforge-ssh-ca-public` | the two CAs' public keys |

   The keys are generated inside the cluster and never leave it. A Secret
   that exists is never changed, so keys and token survive every upgrade.
   The job may create Secrets and ConfigMaps and read these by name;
   nothing else.

2. **The control pod**: one web-facing container and two sidecars, each
   with only the access it needs.

   | Container | Does | Can reach |
   |---|---|---|
   | `dashboard` | serves the web page, passes requests on | no Kubernetes token, no keys |
   | `provisioner` | creates workspaces, volumes and routes | the only container with a Kubernetes token, which works in the workspaces namespace only |
   | `cert-signer` | signs SSH certificates | the only container that can read the CA keys; no network at all, only a Unix socket shared with the provisioner |

3. **Its route**: a `Gateway` object that tells the gateway pods of service
   30 to accept HTTPS for `BASE_DOMAIN` and `*.BASE_DOMAIN` with the
   certificate of service 40, and a `VirtualService` that sends
   `BASE_DOMAIN` to the dashboard. A NetworkPolicy lets only the gateway
   reach the pod, and lets the pod reach only DNS and the Kubernetes API.

The API server's port is read from the cluster while Helm installs (most
clusters use 443 or 6443, some do not), so the policy fits without anybody
looking it up.

`HELM_EXTRA_ARGS` in `config.env` is passed to this release, as with the
older scripts.

### Seeing what is installed

```bash
helm --kube-context kind-podforge list --all-namespaces
```

shows the ten releases: `istio-base`, `istiod`, `istio-ingressgateway`,
`podforge-gateway-tls`, `podforge-workspaces`, `podforge` and four
`ns-...`. `helm status <release> --namespace <namespace> --show-resources`
lists what one of them consists of.

## Step 4: using it

Installing needed Helm only. Using the installation means reading a few
things from the cluster, and the tools for that, in `scripts/`, use
`kubectl`. They work with either way of installing.

```bash
scripts/token.sh             # the admin token (generated in the cluster by service 60)
scripts/trust-ca.sh          # how to make this machine trust the gateway's CA
scripts/pf-ssh demo-0        # SSH into pod demo-0
scripts/status.sh            # what is running
scripts/smoke-test.sh        # checks the whole path end to end
```

1. Open the dashboard and sign in with the token.
2. Create a workspace.
3. Under *SSH certificates*, issue a certificate for your public key and
   save it next to the key as `<key>-cert.pub`.
4. `scripts/pf-ssh <workspace>-0`.

Your browser warns about the certificate, because the CA that signed it was
made minutes ago inside your cluster. Either accept the warning or run
`scripts/trust-ca.sh`: it fetches the CA's certificate from the ConfigMap of
service 40 and prints the command that makes your system trust it. The
main [README](../README.md#connecting-over-ssh) has the details on SSH.

## Any other cluster (AKS, EKS, on-premises)

Nothing below `services/` knows about kind. For a cluster you already have:

```bash
cp config.env.example config.env
```

```bash
# config.env
PODFORGE_CONTEXT=my-cluster                 # its kubectl context
BASE_DOMAIN=pf.example.com                  # a DNS name you control
IMAGE_REGISTRY=myregistry.azurecr.io        # a registry the cluster can pull from
IMAGE_PLATFORMS=linux/amd64                 # what its nodes run on
GATEWAY_SOURCE_RANGES=203.0.113.0/24        # who may connect to the load balancer
```

```bash
podman login myregistry.azurecr.io
platform/images/build.sh --push
platform/services/install-all.sh
```

Afterwards `BASE_DOMAIN`, `*.BASE_DOMAIN` and `*.ssh.BASE_DOMAIN` have to
resolve to the gateway's load balancer.
`helm --kube-context my-cluster status istio-ingressgateway --namespace istio-ingress --show-resources`
shows its address.

The cluster needs Kubernetes 1.29 or newer (1.33 to 1.37 for Istio 1.32), a
default StorageClass for the dev pods' home directories, and an account that
may create namespaces, cluster-wide Istio objects and Roles. The notes per
provider in the main [README](../README.md#notes-per-provider) apply here
unchanged. What `deploy/00-preflight.sh` checks with `kubectl` (node
readiness, StorageClass, network policies) is not checked here, since that
would take `kubectl`; `scripts/smoke-test.sh` finds the same problems after
installing.

One checkout can serve several clusters: `PODFORGE_CONFIG=config.aks.env`
names another settings file, and what the scripts remember per cluster (the
image tag, cached CA certificates) is kept apart in
`.podforge/clusters/<context>/`.

### A certificate you bring

By default the gateway's certificate comes from a CA that exists only in
your cluster. For other people to use the installation without a browser
warning, bring a certificate from a public CA:

1. `GATEWAY_TLS=existing` in `config.env`. Service 40 is then skipped.
2. Put a `kubernetes.io/tls` Secret called `podforge-gateway-tls` into the
   gateway's namespace, valid for `BASE_DOMAIN`, `*.BASE_DOMAIN` and
   `*.ssh.BASE_DOMAIN`. With [cert-manager](https://cert-manager.io) that is
   a `Certificate` object with `secretName: podforge-gateway-tls`; the main
   [README](../README.md#a-certificate-from-a-public-ca) has an example. The
   namespace exists after services 10 to 30, or after
   `platform/services/namespaces.sh`.
3. `platform/services/install-all.sh`.

### Private registries

On AKS with ACR and on EKS with ECR, pulling is a permission of the nodes
and needs nothing here. Any other private registry needs a pull secret in
three namespaces, because a pod from one of the images runs in each:
`istio-ingress` (the certificate job), `podforge-system` and
`podforge-workspaces`. The secret has to be there before the pods are, so:

```bash
platform/services/namespaces.sh       # the namespaces, and nothing else
```

Create the secret in the three namespaces with whatever you manage secrets
with (`kubectl create secret docker-registry podforge-pull ...` is the
plain way; use a token that can only pull). Then name it, in two files next
to the scripts:

```yaml
# platform/services/40-gateway-tls/values.local.yaml
image:
  pullSecrets: [podforge-pull]
```

```yaml
# platform/services/60-podforge-control/values.local.yaml
images:
  pullSecrets: [podforge-pull]
```

and run `install-all.sh`. The second file covers the control pod, its job
and the dev pods.

### A cluster that already has Istio

Service 10 does not install over an Istio it did not install: Helm refuses
to take over the resource types, and the script explains. To use the Istio
that is there, set `INSTALL_ISTIO=no`. Services 10 to 30 are then skipped,
and you tell podforge about your gateway:

| What | Where |
|---|---|
| The namespace of the gateway pods (the certificate goes there) | `GATEWAY_NAMESPACE` |
| The labels of the gateway pods, if not `istio: ingressgateway` | `gateway.selector`, in `60-podforge-control/values.local.yaml` |
| Its Service publishes `HTTPS_PORT` and `SSH_PORT` | yours to arrange; both carry TLS that the gateway terminates |

Istio has to serve the `networking.istio.io/v1` API (Istio 1.22 or newer),
and must let a `Gateway` object in one namespace configure gateway pods in
another, which is Istio's default.

## Terraform

`terraform/` installs the same ten releases: the same charts, values files,
release names and namespaces, in the same order. It is an alternative to
`services/install-all.sh`, not an addition; steps 1 and 2 (cluster, images)
stay as they are.

```bash
cd platform/terraform
cp kind.tfvars.example kind.tfvars        # put in the tag that build.sh printed
terraform init
terraform apply -var-file=kind.tfvars
```

`cloud.tfvars.example` is the starting point for a cluster with a load
balancer.

What the files are:

| File | Holds |
|---|---|
| `versions.tf` | Terraform 1.6 or newer, Helm provider 3.x |
| `providers.tf` | how the provider finds the cluster: a kubeconfig file and one context in it |
| `variables.tf` | the settings; they mirror `config.env` |
| `main.tf` | one `helm_release` per service, one per namespace, and what depends on what |
| `outputs.tf` | the dashboard's URL, the command that prints the admin token, the DNS names |

Things worth knowing:

- **`kube_context` and `image_tag` have no default.** Nothing is installed
  on whatever cluster happens to be current, and the tag has to be one that
  exists (`.podforge/el9-image-tag` after `build.sh`).
- **The order** comes from `depends_on` in `main.tf` and is the dependency
  flow of the table at the top. `terraform destroy` goes through it
  backwards.
- **No secret is in the state file.** The SSH CAs, the admin token and the
  gateway's key are made inside the cluster by the two jobs and are never
  seen by Helm or Terraform. `terraform output admin_token_command` prints
  the `kubectl` command that reads the token.
- **Namespaces survive `terraform destroy`** by default
  (`keep_namespaces = true`), with the keys and volumes in them, and
  `apply` picks them up again. To delete them too: set
  `keep_namespaces = false`, `apply`, then `destroy`.
- **Namespaces that exist already**: `manage_namespaces = false` leaves
  them to whoever made them.
- **A load balancer without `gateway_source_ranges`** is refused, as by the
  scripts.
- **Your own values**: `extra_values = { control = [file("my-values.yaml")] }`,
  one list per service.
- **Private registry**: `image_pull_secrets = ["podforge-pull"]`. To create
  the namespaces first: `terraform apply -target=helm_release.namespace`.
- **Scripts or Terraform, per cluster.** Both manage the same releases; to
  hand a cluster that the scripts installed to Terraform, import each
  release (`terraform import helm_release.control podforge-system/podforge`,
  and so on) rather than applying on top.

## Changing, upgrading, removing

**Change a setting or a values file**: run the service's `install.sh`, or
`install-all.sh`, again.

**New code**: `platform/images/build.sh --kind` (or `--push`) gives a new
tag, and `install-all.sh` rolls the control pod onto it. Existing workspaces
keep the image they were created with.

**A new Istio version**: set `ISTIO_VERSION` and run `install-all.sh`.

**Renew the gateway certificate**: run `40-gateway-tls/install.sh`; it
replaces the certificate when fewer than 30 days are left.

**Remove**, in the reverse order of installing:

```bash
platform/services/remove-all.sh                         # the three podforge releases
platform/services/remove-all.sh --istio                 # and Istio's three
platform/services/remove-all.sh --purge kind-podforge   # and podforge's two namespaces
```

Without `--purge`, everything that holds state stays: the namespaces, the
keys, the certificates, the workspaces and their volumes. Installing again
brings podforge back as it was, with the same admin token.

`--purge` deletes the namespaces `podforge-system` and
`podforge-workspaces` with every workspace, volume and key in them (and
with `--istio` also Istio's two). It cannot be undone, and it wants the
name of the kubectl context typed out, as a guard against cleaning the
wrong cluster. It works with Helm alone: the "keep" mark is taken off the
namespace's release, then the release is uninstalled.

Istio's resource types stay even then. Istio's chart marks them to be
kept, so that removing a chart can never delete every `Gateway` and
`VirtualService` in a cluster.

For the kind cluster, `platform/cluster/kind/delete.sh` is simpler.

## Switching a cluster from deploy/

`deploy/` installs podforge as one release from one chart
(`charts/podforge`). Here the same objects are spread over several
releases, and Helm does not move an object from one release to another. The
scripts recognise a cluster that `deploy/` installed and stop before
changing it.

**A kind cluster**: delete it and start at step 1. Nothing is lost that a
local test cluster needs to keep.

**A cluster with workspaces to keep** (not tried on a real cluster; read it
through first):

1. `deploy/uninstall.sh`. It removes the release and keeps the namespaces,
   the workspaces with their volumes, the Secrets and Istio. Dev pods keep
   running.
2. In `config.env`: `ADOPT_NAMESPACES=yes`, because the namespaces were not
   created by Helm releases of their own.
3. The gateway certificate was made on your machine by
   `deploy/20-secrets.sh`, and the job of service 40 does not overwrite a
   Secret it did not make. Either keep it (`GATEWAY_TLS=existing`; renew it
   with `deploy/20-secrets.sh` as before) or delete the Secret
   `podforge-gateway-tls` in `istio-ingress` and let service 40 issue one
   from a CA inside the cluster, which then has to be trusted anew.
4. `platform/images/build.sh --push` (or `--kind`), then
   `platform/services/install-all.sh`.

The SSH CAs and the admin token are found and kept by the bootstrap job, so
certificates that were issued stay valid. Delete `.podforge/ssh` afterwards
so that `pf-ssh` reads the CA lines afresh.

## How this differs from cluster/ and deploy/

| | `cluster/` + `deploy/` | `platform/` |
|---|---|---|
| Images | Docker; distroless, Debian, Ubuntu | Podman; RHEL 9 compatible (UBI 9 by default) |
| Image names | `podforge/control`, ... | `localhost/podforge-control`, ... (or in your registry) |
| Tools on the installing machine | docker, kubectl, helm, openssl, ssh-keygen | podman, helm |
| SSH CAs, admin token | made on your machine, sent to the cluster | made in the cluster by a job |
| Gateway certificate | from a CA in `.podforge/tls` on your machine (or mkcert) | from a CA in the cluster |
| Helm releases | 4: three of Istio, one `podforge` | 10: six services, four namespaces |
| Namespaces | created with `kubectl` and by the chart | each a Helm release |
| The shared HTTPS `Gateway` object | in `istio-ingress` | in `podforge-system`, so that each podforge release writes to its own namespace only |
| Checks before installing | `deploy/00-preflight.sh` | Helm's own, and the charts' |
| Architecture of images | asks the cluster's nodes | your machine's, or `IMAGE_PLATFORMS` |
| `USE_MKCERT` | used | not used |
| Terraform | no | `platform/terraform` |

What is the same: the settings file, the control pod with its three
containers, every object name, what a dev pod is and how SSH reaches it,
and the tools in `scripts/`.

## Troubleshooting

**"helm could not create the namespace ... exists and cannot be imported"**
The namespace was made by something other than these scripts. Set
`ADOPT_NAMESPACES=yes`
([Namespaces as releases](#namespaces-as-releases)).

**The certificate job or the bootstrap job fails.** Helm's message says
which. The usual reason is that the cluster cannot get the image:

- kind: did `platform/images/build.sh --kind` run after the cluster was
  created? A cluster that was deleted and created again is empty.
- any other cluster: the images have to be in a registry (`--push`), and
  the cluster has to be allowed to pull from it
  ([Private registries](#private-registries)).
- built for the wrong processor: see `IMAGE_PLATFORMS` above.

With `kubectl`: `kubectl -n istio-ingress logs job/podforge-gateway-tls`
or `kubectl -n podforge-system logs job/podforge-bootstrap`. A failed job
stays until the next attempt so that this works.

**"secret ... exists and was not created by podforge-bootstrap"** A Secret
`podforge-gateway-tls` that the job did not make is already there. The job
never overwrites one. Keep it with `GATEWAY_TLS=existing`, or delete it.

**kind does not find the cluster / `--kind` says there is none.** The
cluster runs in Podman and kind looked in Docker. Set
`KIND_EXPERIMENTAL_PROVIDER=podman` for every script that talks to kind.

**kind fails to create a cluster in Podman.** kind supports rootless Podman
only on some setups. On macOS and Windows a rootful machine avoids the
question: `podman machine stop; podman machine set --rootful; podman machine start`.

**`podman build` cannot pull a base image.** `registry.access.redhat.com`
needs no login but does need to be reachable from where Podman runs (on
macOS: from its virtual machine). Behind a proxy, give the machine the proxy
settings, or point the `EL9_*` settings at a mirror.

**The devbox build stops at "No match for argument" or similar.** One of
the packages a dev pod needs is not in the base image's repositories. Use a
full rebuild of RHEL as `EL9_BASE_IMAGE`.

**A gateway pod stuck pulling an image called `auto`.** The cluster's
control plane cannot reach istiod's injection webhook, which is what
replaces that placeholder; on private clusters this is a firewall rule for
TCP 15017 from the control plane to the nodes. See the main
[README](../README.md#troubleshooting).

**FIPS mode.** On nodes that run in FIPS mode, RHEL's OpenSSH does not
accept Ed25519 keys, which this project uses for its SSH certificate
authorities and host keys, and the Go programs are built without Red Hat's
FIPS-validated cryptography. A FIPS-mode cluster is not supported as it
stands.

## What was tested and what was not

None of this has been run against a real cluster. What was done instead:

| What | How it was checked |
|---|---|
| The `bootstrap` program | Go unit tests against an in-memory Kubernetes API: creates what is missing, keeps what exists, repairs, renews; the certificates were also checked with `openssl verify`. |
| The four charts | Rendered with a stand-in for `helm template` (the helm binary was not available), then validated against the Kubernetes 1.29, 1.33 and 1.37 schemas and Istio 1.32.1's, the `restricted` Pod Security rules, and each Role against the API calls the programs really make in the tests. The split charts produce the same objects as `charts/podforge`, apart from the two differences in the table above. |
| The scripts | Dry runs against stand-ins for `helm`, `podman` and `kind` that keep a model of a cluster: installing, running again, each script alone, wrong order, existing namespaces, an existing Istio, an existing installation by `deploy/`, load balancer, registry, removing and purging. |
| The Containerfiles | The control image was built with Podman on an AlmaLinux 9 base and run. The signer and devbox images were built as far as their package installation, which could not run where this was written (no access to the package repositories); nothing was pulled from Red Hat's registry. |
| The dev pod's `sshd_config` | Every option was checked against the option table of OpenSSH 8.7, the version in RHEL 9. It was not run against that version. |
| Terraform | The files were parsed and compared with the scripts (releases, charts, values files, order). Terraform was never run. |

So expect a first real run to turn up something. The likeliest places: a
package name in a Containerfile, a Helm detail that the stand-in did not
model, a Terraform type error. Each script says what it was doing when it
stops.

## Files in this folder

```
README.md                    this guide
lib.sh                       what the scripts here share; builds on scripts/lib.sh
cluster/kind/                create.sh, delete.sh, cluster.yaml: the local kind cluster
images/
  build.sh                   podman build; --kind loads, --push pushes
  control/Containerfile      control and signer images
  devbox/Containerfile       dev pod image
charts/namespace/            chart: one Namespace with its labels
services/
  install-all.sh             the six services in order
  remove-all.sh              remove them again; --istio, --purge
  namespaces.sh              only the namespaces, ahead of time
  10-istio-base/             install.sh, values.yaml
  20-istiod/                 install.sh, values.yaml
  30-istio-ingress/          install.sh, values.yaml, values-nodeport.yaml, values-loadbalancer.yaml
  40-gateway-tls/            install.sh, chart/
  50-podforge-workspaces/    install.sh, chart/
  60-podforge-control/       install.sh, chart/
terraform/                   the same releases as Terraform resources
```

Elsewhere in the repository, added for this folder: `src/cmd/bootstrap` and
`src/internal/bootstrap` (the program the two jobs run), a section at the
end of `config.env.example`, and in `scripts/` the ability to fetch the
gateway CA's certificate from the cluster.
