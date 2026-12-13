# podforge - everyday commands. `make` or `make help` lists them.
SHELL := bash
.DEFAULT_GOAL := help
.PHONY: help up down purge status token smoke ssh-config cluster istio secrets images deploy \
        test test-ssh e2e-containers e2e-ui lint validate web dev trust-ca

help: ## Show this list
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[1m%-16s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

##@ Cluster
up: ## Create the kind cluster and install everything (safe to re-run)
	@bash scripts/up.sh

down: ## Delete the kind cluster (workspaces and volumes go with it)
	@bash scripts/down.sh

purge: ## Delete the cluster and the local state in .podforge/
	@bash scripts/down.sh --purge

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

##@ Single steps of `make up`
cluster: ## kind cluster only
	@bash scripts/10-cluster.sh

istio: ## Install or upgrade Istio
	@bash scripts/20-istio.sh

secrets: ## Create missing secrets (gateway TLS, SSH CAs, admin token)
	@bash scripts/30-secrets.sh

images: ## Build the images and load them into kind
	@bash scripts/40-images.sh

deploy: ## helm upgrade --install podforge
	@bash scripts/50-deploy.sh

##@ Development (no cluster needed)
test: ## Go unit tests (the signer tests need ssh-keygen)
	cd src && go vet ./... && go test -race ./...

test-ssh: ## Run the dev pod's sshd for real and try certificate logins (needs OpenSSH server)
	bash hack/test-devbox-ssh.sh

e2e-containers: ## Run the built images end to end with plain Docker (after `make images` or docker build)
	bash hack/e2e-containers.sh

e2e-ui: web ## Click through the dashboard in a headless browser (needs Python Playwright)
	python3 hack/ui-flow.py

web: ## Build the dashboard into web/dist
	cd web && npm ci --no-audit --no-fund && npm run build

dev: web ## Run dashboard + provisioner + signer locally against a simulated cluster
	cd src && go run ./cmd/devstack --static-dir ../web/dist --seed

lint: ## shellcheck, go vet, helm lint
	shellcheck -x scripts/*.sh scripts/pf-ssh hack/*.sh images/devbox/*.sh
	cd src && test -z "$$(gofmt -l .)" && go vet ./...
	helm lint charts/podforge

validate: ## Check chart and run-time objects against Kubernetes/Istio schemas, RBAC and Pod Security
	@rm -rf .podforge/validate && mkdir -p .podforge/validate
	cd src && PODFORGE_DUMP_DIR=$(CURDIR)/.podforge/validate go test -count=1 ./internal/provisioner/ >/dev/null
	helm template podforge charts/podforge --namespace podforge-system > .podforge/validate/chart.yaml
	python3 hack/validate.py --manifests .podforge/validate/chart.yaml --dump-dir .podforge/validate $(if $(ISTIO_CRDS),--istio-crds $(ISTIO_CRDS),)
