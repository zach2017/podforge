#!/usr/bin/env python3
"""Static checks for everything podforge sends to a cluster.

It validates two sets of objects:

  * the manifests rendered from the Helm chart, and
  * the objects the provisioner creates at run time, captured from the unit
    tests (they run against an in-memory API and dump what they applied).

Checks

  1. every object matches the Kubernetes OpenAPI schema, unknown fields
     included (a typo in a field name is an error, not something silently
     dropped by the API server);
  2. Istio Gateways and VirtualServices match the schemas in Istio's CRDs;
  3. every API call the provisioner made in the tests is allowed by the Role
     in the chart, and the Role grants nothing the tests never used;
  4. every pod (control pod, bootstrap jobs and dev pods) satisfies the
     "restricted" Pod Security Standard;
  5. for the charts in platform/services: every API call the two bootstrap
     jobs made in the tests, down to the name of the object, is allowed by
     the Role their chart gives them, and that Role grants nothing more.

Usage

    pip install kubernetes-validate jsonschema pyyaml
    mkdir -p /tmp/pf-dump
    (cd src && PODFORGE_DUMP_DIR=/tmp/pf-dump go test ./internal/provisioner/)
    (cd src && PODFORGE_DUMP_DIR=/tmp/pf-dump go test ./internal/bootstrap/)
    helm template podforge charts/podforge -n podforge-system > /tmp/pf-rendered.yaml
    python3 hack/validate.py --manifests /tmp/pf-rendered.yaml --dump-dir /tmp/pf-dump \\
        --istio-crds path/to/istio/manifests/charts/base/files/crd-all.gen.yaml

For the charts in platform/services, render the three into one file (each
with its own release name and namespace) and validate that:

    s=platform/services
    { helm template podforge-gateway-tls $s/40-gateway-tls/chart -n istio-ingress
      helm template podforge-workspaces $s/50-podforge-workspaces/chart -n podforge-workspaces
      helm template podforge $s/60-podforge-control/chart -n podforge-system
    } > /tmp/pf-rendered.yaml

--istio-crds is optional; without it the Istio objects are only listed.
"""

import argparse
import copy
import glob
import json
import os
import sys

import jsonschema
import kubernetes_validate
import yaml

ISTIO_GROUP = "networking.istio.io"
RBAC_ROLE_SUFFIX = "-provisioner"
ALLOWED_VOLUME_TYPES = {
    "configMap", "csi", "downwardAPI", "emptyDir", "ephemeral",
    "persistentVolumeClaim", "projected", "secret",
}

problems = []
notes = []


def problem(where, message):
    problems.append(f"{where}: {message}")


def ident(obj):
    md = obj.get("metadata", {})
    ns = md.get("namespace")
    return f"{obj.get('kind')}/{ns + '/' if ns else ''}{md.get('name')}"


# --------------------------------------------------------------------------
# 1. Kubernetes OpenAPI
# --------------------------------------------------------------------------

def kube_version(requested):
    available = sorted(
        (tuple(int(p) for p in os.path.basename(d).lstrip("v").split(".")[:2])
         for d in glob.glob(os.path.join(os.path.dirname(kubernetes_validate.__file__), "kubernetes-json-schema", "v*"))
         if os.path.basename(d).lstrip("v").split(".")[0].isdigit()),
    )
    if requested:
        return requested
    if not available:
        return "1.31"
    major, minor = available[-1]
    return f"{major}.{minor}"


def check_kubernetes(obj, source, version):
    try:
        kubernetes_validate.validate(obj, version, strict=True)
    except Exception as exc:  # the library raises several exception types
        problem(f"{source} {ident(obj)}", f"Kubernetes schema ({version}): {str(exc).splitlines()[0][:300]}")


# --------------------------------------------------------------------------
# 2. Istio CRDs
# --------------------------------------------------------------------------

def strict_schema(node):
    """CRD schemas prune unknown fields; make them errors instead."""
    if isinstance(node, dict):
        if "properties" in node and not node.get("x-kubernetes-preserve-unknown-fields") \
                and "additionalProperties" not in node:
            node["additionalProperties"] = False
        # Not JSON Schema: int-or-string is expressed with a Kubernetes extension.
        if node.pop("x-kubernetes-int-or-string", False):
            node.pop("type", None)
        for value in node.values():
            strict_schema(value)
    elif isinstance(node, list):
        for value in node:
            strict_schema(value)
    return node


def load_istio_schemas(path):
    schemas = {}
    with open(path) as fh:
        for crd in yaml.safe_load_all(fh):
            if not crd or crd.get("kind") != "CustomResourceDefinition":
                continue
            kind = crd["spec"]["names"]["kind"]
            for version in crd["spec"]["versions"]:
                schema = strict_schema(copy.deepcopy(version["schema"]["openAPIV3Schema"]))
                # apiVersion, kind and metadata are handled by the API server.
                schema.setdefault("properties", {}).update({"apiVersion": {}, "kind": {}, "metadata": {}})
                schemas[(f"{crd['spec']['group']}/{version['name']}", kind)] = schema
    return schemas


def check_istio(obj, source, schemas):
    key = (obj.get("apiVersion"), obj.get("kind"))
    if schemas is None:
        notes.append(f"not schema-checked (no --istio-crds): {source} {ident(obj)}")
        return
    schema = schemas.get(key)
    if schema is None:
        problem(f"{source} {ident(obj)}", f"no CRD schema for {key[0]} {key[1]}")
        return
    body = {k: v for k, v in obj.items() if k != "status"}
    for err in jsonschema.Draft7Validator(schema).iter_errors(body):
        path = ".".join(str(p) for p in err.absolute_path)
        problem(f"{source} {ident(obj)}", f"Istio schema: {path}: {err.message[:200]}")
    check_istio_semantics(obj, source)


def check_istio_semantics(obj, source):
    """Rules Istio's validating webhook enforces that the schema cannot express."""
    where = f"{source} {ident(obj)}"
    spec = obj.get("spec", {})
    if obj["kind"] == "Gateway":
        names = [s["port"]["name"] for s in spec.get("servers", [])]
        if len(names) != len(set(names)):
            problem(where, "port names within a Gateway must be unique")
        if not spec.get("servers"):
            problem(where, "a Gateway needs at least one server")
        for server in spec.get("servers", []):
            proto, tls = server["port"]["protocol"], server.get("tls")
            if proto in ("HTTPS", "TLS") and not tls:
                problem(where, f"{proto} server without tls settings")
            if tls and tls.get("mode") == "SIMPLE" and not tls.get("credentialName"):
                problem(where, "SIMPLE TLS needs a credentialName")
    if obj["kind"] == "VirtualService":
        if not (spec.get("http") or spec.get("tcp") or spec.get("tls")):
            problem(where, "a VirtualService needs http, tcp or tls routes")
        for gw in spec.get("gateways", []):
            if gw != "mesh" and "/" not in gw:
                problem(where, f"gateway {gw!r} should be namespace/name")


# --------------------------------------------------------------------------
# 3. RBAC
# --------------------------------------------------------------------------

def check_rbac(rendered, dump_dir):
    roles = [o for o in rendered if o.get("kind") == "Role" and o["metadata"]["name"].endswith(RBAC_ROLE_SUFFIX)]
    if not roles:
        problem("chart", "no provisioner Role found")
        return
    rules = roles[0].get("rules", [])
    used = set()
    for path in glob.glob(os.path.join(dump_dir, "*.accesses.json")):
        for access in json.load(open(path)):
            used.add((access["verb"], access["group"], access["resource"]))
    if not used:
        problem("rbac", f"no recorded API accesses in {dump_dir}; run the Go tests with PODFORGE_DUMP_DIR set")
        return
    granted = {(verb, group, resource)
               for rule in rules for group in rule["apiGroups"]
               for resource in rule["resources"] for verb in rule["verbs"]}
    for verb, group, resource in sorted(used - granted):
        problem("rbac", f"the provisioner calls '{verb}' on {group or 'core'}/{resource} but the Role does not allow it")
    for verb, group, resource in sorted(granted - used):
        problem("rbac", f"the Role allows '{verb}' on {group or 'core'}/{resource} but no test exercises it (least privilege)")
    notes.append(f"rbac: {len(used)} distinct API accesses, all covered by the Role, none unused")


# --------------------------------------------------------------------------
# 5. The bootstrap jobs' Roles (charts in platform/services)
# --------------------------------------------------------------------------

def check_bootstrap_rbac(rendered, dump_dir):
    """A bootstrap job is a Job whose container runs /usr/local/bin/bootstrap;
    its first argument is the command. Its Role is found the way the cluster
    finds it: service account -> RoleBinding -> Role, all in its namespace."""
    jobs = []
    for obj in rendered:
        if obj.get("kind") != "Job":
            continue
        container = obj["spec"]["template"]["spec"]["containers"][0]
        if (container.get("command") or [""])[0].endswith("/bootstrap"):
            jobs.append((obj, container))
    if not jobs:
        return
    recorded = {}
    for path in glob.glob(os.path.join(dump_dir, "*.bootstrap.json")):
        dump = json.load(open(path))
        for a in dump["accesses"]:
            recorded.setdefault(dump["command"], set()).add((a["verb"], a["group"], a["resource"], a["name"]))
    for job, container in jobs:
        where = ident(job)
        command = container["args"][0]
        namespace = job["metadata"].get("namespace")
        account = job["spec"]["template"]["spec"].get("serviceAccountName")
        used = recorded.get(command)
        if not used:
            problem(where, f"no recorded API accesses for 'bootstrap {command}' in {dump_dir}; run the Go tests of internal/bootstrap with PODFORGE_DUMP_DIR set")
            continue
        role_names = [b["roleRef"]["name"] for b in rendered
                      if b.get("kind") == "RoleBinding" and b["metadata"].get("namespace") == namespace
                      and b["roleRef"]["kind"] == "Role"
                      and any(s.get("kind") == "ServiceAccount" and s.get("name") == account
                              and s.get("namespace", namespace) == namespace for s in b.get("subjects", []))]
        roles = [r for r in rendered if r.get("kind") == "Role" and r["metadata"].get("namespace") == namespace
                 and r["metadata"]["name"] in role_names]
        if len(roles) != 1:
            problem(where, f"expected exactly one Role bound to service account {namespace}/{account}, found {len(roles)}")
            continue
        if any(b.get("kind") == "ClusterRoleBinding" and any(s.get("name") == account and s.get("namespace") == namespace
                                                           for s in b.get("subjects", [])) for b in rendered):
            problem(where, f"service account {namespace}/{account} is bound cluster-wide")
        # one entry per verb, resource and name; "" stands for "any name"
        granted = {(verb, group, resource, name)
                   for rule in roles[0].get("rules", []) for group in rule["apiGroups"]
                   for resource in rule["resources"] for verb in rule["verbs"]
                   for name in (rule.get("resourceNames") or [""])}
        def allowed(access):
            verb, group, resource, name = access
            return (verb, group, resource, "") in granted or (name != "" and (verb, group, resource, name) in granted)
        for access in sorted(used):
            if not allowed(access):
                verb, group, resource, name = access
                problem("rbac", f"'bootstrap {command}' calls '{verb}' on {group or 'core'}/{resource} {name or '(no name)'} but its Role does not allow it")
        for verb, group, resource, name in sorted(granted):
            if not any(a[:3] == (verb, group, resource) and (name == "" or a[3] == name) for a in used):
                problem("rbac", f"the Role of 'bootstrap {command}' allows '{verb}' on {group or 'core'}/{resource} {name or '(any name)'} but no test exercises it (least privilege)")
            if name == "" and verb not in ("create",):
                problem("rbac", f"the Role of 'bootstrap {command}' allows '{verb}' on every {resource} in the namespace; only 'create' cannot be limited to names")
        notes.append(f"rbac: 'bootstrap {command}' made {len(used)} distinct API accesses, all covered by its Role, none unused")


# --------------------------------------------------------------------------
# 4. Pod Security Standard "restricted"
# --------------------------------------------------------------------------

def check_restricted(where, pod):
    psc = pod.get("securityContext", {})
    for flag in ("hostNetwork", "hostPID", "hostIPC"):
        if pod.get(flag):
            problem(where, f"{flag} is not allowed")
    for volume in pod.get("volumes", []):
        kinds = set(volume) - {"name"}
        if not kinds <= ALLOWED_VOLUME_TYPES:
            problem(where, f"volume {volume['name']} uses a type restricted pods may not use: {sorted(kinds)}")
    containers = pod.get("initContainers", []) + pod.get("containers", [])
    for c in containers:
        sc = c.get("securityContext", {})
        name = f"{where} container {c['name']}"
        if sc.get("privileged"):
            problem(name, "privileged")
        if sc.get("allowPrivilegeEscalation") is not False:
            problem(name, "allowPrivilegeEscalation must be false")
        caps = sc.get("capabilities", {})
        if "ALL" not in caps.get("drop", []):
            problem(name, "capabilities.drop must include ALL")
        if set(caps.get("add", [])) - {"NET_BIND_SERVICE"}:
            problem(name, f"capabilities.add {caps.get('add')} not allowed")
        if not (sc.get("runAsNonRoot", psc.get("runAsNonRoot")) is True):
            problem(name, "runAsNonRoot must be true")
        if sc.get("runAsUser", psc.get("runAsUser", 1)) == 0:
            problem(name, "runAsUser must not be 0")
        seccomp = (sc.get("seccompProfile") or psc.get("seccompProfile") or {}).get("type")
        if seccomp not in ("RuntimeDefault", "Localhost"):
            problem(name, "seccompProfile must be RuntimeDefault or Localhost")
        for port in c.get("ports", []):
            if port.get("hostPort"):
                problem(name, "hostPort is not allowed")
        if sc.get("readOnlyRootFilesystem") is not True:
            notes.append(f"{name}: root filesystem is writable (allowed, but podforge sets it read-only everywhere)")
    if 0 in psc.get("supplementalGroups", []) or psc.get("fsGroup") == 0:
        problem(where, "root group in supplementalGroups/fsGroup")


def pod_templates(obj):
    if obj.get("kind") in ("Deployment", "StatefulSet", "DaemonSet", "Job"):
        yield obj["spec"]["template"]["spec"]
    elif obj.get("kind") == "Pod":
        yield obj["spec"]


# --------------------------------------------------------------------------

def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifests", required=True, help="rendered chart (file, or - for stdin)")
    ap.add_argument("--dump-dir", help="directory with *.objects.json / *.accesses.json from the Go tests")
    ap.add_argument("--istio-crds", help="Istio crd-all.gen.yaml")
    ap.add_argument("--kube-version", help="Kubernetes schema version, e.g. 1.33 (default: newest bundled)")
    args = ap.parse_args()

    version = kube_version(args.kube_version)
    istio = load_istio_schemas(args.istio_crds) if args.istio_crds else None

    stream = sys.stdin if args.manifests == "-" else open(args.manifests)
    rendered = [d for d in yaml.safe_load_all(stream) if d]
    sets = [("chart", rendered)]
    if args.dump_dir:
        runtime, seen = [], set()
        for path in sorted(glob.glob(os.path.join(args.dump_dir, "*.objects.json"))):
            for obj in json.load(open(path)):
                # The same object shape appears in many tests; check each once.
                fingerprint = json.dumps({k: v for k, v in obj.items() if k != "metadata"}, sort_keys=True) + ident(obj)
                if fingerprint not in seen:
                    seen.add(fingerprint)
                    runtime.append(obj)
        sets.append(("runtime", runtime))

    counts = {}
    for source, objects in sets:
        for obj in objects:
            kind = obj.get("kind", "?")
            counts[(source, kind)] = counts.get((source, kind), 0) + 1
            if obj.get("apiVersion", "").startswith(ISTIO_GROUP + "/"):
                check_istio(obj, source, istio)
            else:
                check_kubernetes(obj, source, version)
            for pod in pod_templates(obj):
                check_restricted(f"{source} {ident(obj)}", pod)

    if args.dump_dir:
        check_rbac(rendered, args.dump_dir)
        check_bootstrap_rbac(rendered, args.dump_dir)

    print(f"Kubernetes schema version: {version}; Istio CRD schemas: {'yes' if istio else 'no'}")
    for (source, kind), n in sorted(counts.items()):
        print(f"  {source:8} {n:4} x {kind}")
    for note in sorted(set(notes)):
        print("note:", note)
    if problems:
        print(f"\n{len(problems)} problem(s):")
        for p in problems:
            print("  -", p)
        return 1
    print("\nall checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
