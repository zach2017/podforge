# podforge - everyday commands. `make` or `make help` lists them.
SHELL := bash
.DEFAULT_GOAL := help
.PHONY: help up down purge cluster deploy undeploy preflight istio secrets images release \
        status token smoke ssh-config trust-ca \
        test test-ssh e2e-containers e2e-ui lint validate web dev

help: ## Show this list
	@awk 'BEGIN {FS = ":.*## "} /^##@ / {printf "\n%s\n", substr($$0, 5)} /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[1m%-16s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

##@ Local cluster (kind)
up: ## Create the kind cluster and install everything on it (safe to re-run)
	@bash cluster/kind/create.sh
	@bash deploy/install.sh

down: ## Delete the kind cluster (workspaces and volumes go with it)
	@bash cluster/kind/delete.sh

purge: ## Delete the kind cluster and its local state in .podforge/ (the gateway's CA)
	@bash cluster/kind/delete.sh --purge

cluster: ## Create the kind cluster only
	@bash cluster/kind/create.sh

##@ Any cluster: the kubectl context PODFORGE_CONTEXT of config.env (empty: the kind cluster)
deploy: ## Install or upgrade everything on the cluster (safe to re-run)
	@bash deploy/install.sh

undeploy: ## Remove the podforge release; see deploy/uninstall.sh --help for more
	@bash deploy/uninstall.sh

preflight: ## Step: check the tools and the cluster
	@bash deploy/00-preflight.sh

istio: ## Step: install or upgrade Istio and its ingress gateway
	@bash deploy/10-istio.sh

secrets: ## Step: create missing secrets (gateway TLS, SSH CAs, admin token)
	@bash deploy/20-secrets.sh

images: ## Step: build the images; load them into kind or push them to IMAGE_REGISTRY
	@bash deploy/30-images.sh

release: ## Step: helm upgrade --install podforge
	@bash deploy/40-podforge.sh

##@ Using it
status: ## Show what is running and where to reach it
	@bash scripts/status.sh

token: ## Print the dashboard admin token
	@bash scripts/token.sh

smoke: ## End-to-end check of the running installation (creates and deletes workspace "smoke")
	@bash scripts/smoke-test.sh

trust-ca: ## Show how to trust the gateway's local CA on this machine
	@bash scripts/trust-ca.sh

ssh-config: ## Print a ~/.ssh/config block for the dev pods
	@bash scripts/pf-ssh --print-config

##@ Development (no cluster needed)
test: ## Go unit tests (the signer tests need ssh-keygen)
	cd src && go vet ./... && go test -race ./...

test-ssh: ## Run the dev pod's sshd for real and try certificate logins (needs OpenSSH server)
	bash hack/test-devbox-ssh.sh

e2e-containers: ## Run the built images end to end with plain Docker (after `make images` on kind, or docker build)
	bash hack/e2e-containers.sh

e2e-ui: web ## Click through the dashboard in a headless browser (needs Python Playwright)
	python3 hack/ui-flow.py

web: ## Build the dashboard into web/dist
	cd web && npm ci --no-audit --no-fund && npm run build

dev: web ## Run dashboard + provisioner + signer locally against a simulated cluster
	cd src && go run ./cmd/devstack --static-dir ../web/dist --seed

lint: ## shellcheck, go vet, helm lint
	shellcheck -x cluster/kind/*.sh deploy/*.sh scripts/*.sh scripts/pf-ssh hack/*.sh images/devbox/*.sh
	cd src && test -z "$$(gofmt -l .)" && go vet ./...
	helm lint charts/podforge

validate: ## Check chart and run-time objects against Kubernetes/Istio schemas, RBAC and Pod Security
	@rm -rf .podforge/validate && mkdir -p .podforge/validate
	cd src && PODFORGE_DUMP_DIR=$(CURDIR)/.podforge/validate go test -count=1 ./internal/provisioner/ >/dev/null
	helm template podforge charts/podforge --namespace podforge-system > .podforge/validate/chart.yaml
	python3 hack/validate.py --manifests .podforge/validate/chart.yaml --dump-dir .podforge/validate $(if $(ISTIO_CRDS),--istio-crds $(ISTIO_CRDS),)
