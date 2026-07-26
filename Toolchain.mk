
# ENVTEST_K8S_VERSION is the k8s version that envtest will download (i.e. 1.36)
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime)
GOLANGCI_LINT_VERSION = v2.12.2
HELM_VERSION = v4.2.3
KIND_VERSION = v0.32.0
KO_VERSION = 0.19.1
YQ_VERSION = v4.53.3

BIN = $(CURDIR)/bin
$(BIN):
	$(info $(M) running $@)
	mkdir -p $(BIN)

ENVTEST := $(BIN)/setup-envtest-$(ENVTEST_VERSION)
$(ENVTEST): | $(BIN)
	$(info $(M) installing setup-envtest)
	@{ \
	OSTYPE=$(shell uname | awk '{print tolower($$0)}') && ARCH=$(shell go env GOARCH) && \
	curl -sSLfo $(ENVTEST) $(CURL_GH_AUTH) https://github.com/kubernetes-sigs/controller-runtime/releases/download/$(ENVTEST_VERSION)/setup-envtest-$${OSTYPE}-$${ARCH} ;\
	}
	chmod +x $(ENVTEST)

GOLANGCI_LINT := $(BIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)
$(GOLANGCI_LINT): | $(BIN)
	$(info $(M) installing golangci-lint)
	curl -sSfL $(CURL_GH_AUTH) https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh | sh -s $(GOLANGCI_LINT_VERSION)
	mv $(BIN)/golangci-lint $(GOLANGCI_LINT)

HELM := $(BIN)/helm-$(HELM_VERSION)
$(HELM): | $(BIN)
	$(info $(M) installing helm)
	curl -sSfL $(CURL_GH_AUTH) https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | HELM_INSTALL_DIR=$(BIN) bash -s -- -v $(HELM_VERSION) --no-sudo
	mv $(BIN)/helm $(HELM)

KIND := $(BIN)/kind-$(KIND_VERSION)
$(KIND): | $(BIN)
	$(info $(M) installing kind)
	@{ \
	OSTYPE=$(shell uname | awk '{print tolower($$0)}') && ARCH=$(shell go env GOARCH) && \
	curl -sSLfo $(KIND) $(CURL_GH_AUTH) https://github.com/kubernetes-sigs/kind/releases/download/$(KIND_VERSION)/kind-$${OSTYPE}-$${ARCH} ;\
	}
	chmod +x $(KIND)

KO := $(BIN)/ko-v$(KO_VERSION)
$(KO): | $(BIN)
	$(info $(M) installing ko)
	@{ \
	OSTYPE=$(shell uname) && ARCH=$(shell go env GOARCH) && \
	if [ "`go env GOARCH`" = "amd64" ]; then ARCH="x86_64"; fi && \
	curl -sSLfo $(KO).tar.gz $(CURL_GH_AUTH) https://github.com/ko-build/ko/releases/download/v$(KO_VERSION)/ko_$(KO_VERSION)_$${OSTYPE}_$${ARCH}.tar.gz ;\
	}
	tar -zxvf $(KO).tar.gz -C $(BIN) ko
	mv $(BIN)/ko $(KO)
	chmod +x $(KO)
	rm $(KO).tar.gz

YQ := $(BIN)/yq-$(YQ_VERSION)
$(YQ): | $(BIN)
	$(info $(M) installing yq)
	@{ \
	OSTYPE=$(shell uname | awk '{print tolower($$0)}') && ARCH=$(shell go env GOARCH) && \
	curl -sSLfo $(YQ) $(CURL_GH_AUTH) https://github.com/mikefarah/yq/releases/download/$(YQ_VERSION)/yq_$${OSTYPE}_$${ARCH} ;\
	}
	chmod +x $(YQ)
