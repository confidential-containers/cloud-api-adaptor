include ../Makefile.defaults
include ./Makefile.inc

SE_BOOT   ?= false
IS_DEBIAN := $(shell if grep -q 'ID_LIKE=debian' /etc/os-release; then echo "true"; else echo "false"; fi)

REGISTRY ?= ghcr.io/confidential-containers
ifeq ($(PODVM_TAG),)
	PODVM_TAG := $(VERSIONS_HASH)
endif
PODVM_BUILDER_IMAGE ?= $(REGISTRY)/podvm-builder-ubuntu-$(DISTRO_ARCH):$(PODVM_TAG)
SUFFIX = $(if $(filter true,$(DEBUG)),-debug)
PODVM_BINARIES_IMAGE ?= $(REGISTRY)/podvm-binaries$(SUFFIX)-ubuntu-$(DISTRO_ARCH):$(PODVM_TAG)
BINARIES_TREE = ./resources/binaries-tree$(SUFFIX)
PODVM_IMAGE ?= $(REGISTRY)/podvm-generic-ubuntu$(if $(filter $(SE_BOOT),true),-se,)-$(DISTRO_ARCH):$(PODVM_TAG)
PODVM_CONTAINER_NAME ?= $(REGISTRY)/podvm-docker-image-$(DISTRO_ARCH)
PODVM_BYOM_BINARIES_IMAGE ?= $(REGISTRY)/podvm-byom-binaries-ubuntu-$(DISTRO_ARCH)
PODVM_BYOM_E2E_CONTAINER_NAME ?= $(REGISTRY)/podvm-byom-e2e-image-$(DISTRO_ARCH)
VERIFY_PROVENANCE ?= no
EXPORT_BINARIES ?= true
DEBUG ?= false
MKOSI_VERSION ?= v26

_SHA := $(shell git rev-parse --short HEAD)
_SHA_DIRTY := $(shell [ -n "$$(git status --porcelain 2>/dev/null)" ] && printf -- '-dirty')
IMAGE_VERSION ?= $(_SHA)$(_SHA_DIRTY)

export IMAGE_VERSION
export MKOSI_VERSION

.DEFAULT_GOAL := all
.PHONY: all
all: image

.PHONY: debug
debug: image-debug

.PHONY: sftp
sftp: podvm-binaries image-sftp

.PHONY: container
container: podvm-binaries image-container

.PHONY: byom-e2e-container
byom-e2e-container: image-byom-e2e-container

DISTRO_NAME := ubuntu
DISTRO_IMAGE := ubuntu:24.04
DISTRO_RELEASE := noble
DISTRO_REPOS := --repositories=universe
PKG_INSTALL := apt-get update && apt-get install -y debian-archive-keyring

define run_mkosi_in_container
	docker run --rm --privileged \
		-v "$(shell pwd)":/workspace \
		-w /workspace \
		$(DISTRO_IMAGE) \
		bash -c "$(PKG_INSTALL) bubblewrap coreutils git python3; mkdir -p /build; git clone -b $(MKOSI_VERSION) https://github.com/systemd/mkosi /build/mkosi; export PATH="/build/mkosi/bin:$$PATH"; mkosi --tools-tree=default --tools-tree-release=$(DISTRO_RELEASE) --tools-tree-distribution=$(DISTRO_NAME) --distribution=$(DISTRO_NAME) --release=$(DISTRO_RELEASE) $(DISTRO_REPOS) $(1)"
endef

.PHONY: podvm-binaries podvm-binaries-debug
podvm-binaries: DEBUG=false
podvm-binaries-debug: DEBUG=true

podvm-binaries podvm-binaries-debug:
	@echo "Building podvm binaries using Docker..."
	rm -rf "$(BINARIES_TREE)"
ifeq ($(IS_DEBIAN),true)
	docker buildx use default
endif
	docker buildx build \
		-t $(PODVM_BINARIES_IMAGE) \
		--progress=plain \
		--build-arg GO_VERSION=$(GO_VERSION) \
		--build-arg ARCH=$(ARCH) \
		--build-arg GO_ARCH=$(GO_ARCH) \
		--build-arg DISTRO_ARCH=$(DISTRO_ARCH) \
		--build-arg PROTOC_VERSION=$(PROTOC_VERSION) \
		--build-arg PROTOC_ARCH=$(PROTOC_ARCH) \
		--build-arg YQ_VERSION=$(YQ_VERSION) \
		--build-arg YQ_CHECKSUM=$(YQ_CHECKSUM_$(YQ_ARCH)) \
		--build-arg YQ_ARCH=$(YQ_ARCH) \
		--build-arg ORAS_VERSION=$(ORAS_VERSION) \
		--build-arg TEE_PLATFORM=$(TEE_PLATFORM) \
		--build-arg PAUSE_REPO=$(PAUSE_REPO) \
		--build-arg PAUSE_VERSION=$(PAUSE_VERSION) \
		--build-arg PAUSE_BIN=$(PAUSE_BIN) \
		--build-arg IMAGE_NAME=mkosi-podvm-binaries \
		--build-arg VERIFY_PROVENANCE=$(VERIFY_PROVENANCE) \
		--build-arg DEBUG=$(DEBUG) \
		$(if $(AUTHFILE),--build-arg AUTHFILE=$(AUTHFILE),) \
		$(if $(DEFAULT_AGENT_POLICY_FILE),--build-arg DEFAULT_AGENT_POLICY_FILE=$(DEFAULT_AGENT_POLICY_FILE),) \
		$(if $(filter $(EXPORT_BINARIES),false),--load,-o type=local,dest="$(BINARIES_TREE)") \
		$(DOCKER_OPTS) \
		-f Dockerfile.podvm_binaries ../../

PHONY: insecure-builder
insecure-builder:
	docker buildx ls | grep "^insecure-builder" || docker buildx create \
		--driver-opt image=moby/buildkit:master \
		--name insecure-builder \
		--buildkitd-flags '--allow-insecure-entitlement security.insecure'

.PHONY: image
image: podvm-binaries insecure-builder
	rm -rf ./build
	@echo "Building image..."
ifeq ($(SE_BOOT),true)
	$(call run_mkosi_in_container,--profile production)
	sudo -E ../hack/build-s390x-se-image.sh
else ifeq ($(ARCH),s390x)
	$(call run_mkosi_in_container,--profile production)
	sudo -E ../hack/build-s390x-image.sh
else
	mkdir -p build
	docker buildx build \
		-f Dockerfile.mkosi \
		-t $(PODVM_IMAGE) \
		--build-arg PROFILE=production \
		--build-arg IMAGE_VERSION \
		--build-arg MKOSI_VERSION \
		--progress=plain \
		-o type=local,dest=./build \
		--builder insecure-builder \
		--allow security.insecure \
		.
	qemu-img convert -f raw -O qcow2 build/system.raw build/podvm-ubuntu-$(DISTRO_ARCH).qcow2
endif

.PHONY: image-debug
image-debug: podvm-binaries-debug insecure-builder
	rm -rf ./build
	@echo "Building debug image..."
ifeq ($(SE_BOOT),true)
	$(call run_mkosi_in_container,--profile debug)
	sudo -E ../hack/build-s390x-se-image.sh
else ifeq ($(ARCH),s390x)
	$(call run_mkosi_in_container,--profile debug)
	sudo -E ../hack/build-s390x-image.sh
else

	mkdir -p build
	docker buildx build \
		-f Dockerfile.mkosi \
		-t $(PODVM_IMAGE) \
		--build-arg PROFILE=debug \
		--build-arg IMAGE_VERSION \
		--build-arg MKOSI_VERSION \
		--progress=plain \
		-o type=local,dest=./build \
		--builder insecure-builder \
		--allow security.insecure \
		.
	qemu-img convert -f raw -O qcow2 build/system.raw build/podvm-ubuntu-$(DISTRO_ARCH).qcow2
endif

PHONY: image-sftp
image-sftp: insecure-builder
	rm -rf ./build
	@echo "Building sftp image..."
ifeq ($(SE_BOOT),true)
	$(call run_mkosi_in_container,--profile sftp)
	sudo -E ../hack/build-s390x-se-image.sh
else ifeq ($(ARCH),s390x)
	$(call run_mkosi_in_container,--profile sftp)
	sudo -E ../hack/build-s390x-image.sh
else
	mkdir -p build
	docker buildx build \
		-f Dockerfile.mkosi \
		-t $(PODVM_IMAGE) \
		--build-arg PROFILE=sftp \
		--build-arg IMAGE_VERSION \
		--build-arg MKOSI_VERSION \
		--progress=plain \
		-o type=local,dest=./build \
		--builder insecure-builder \
		--allow security.insecure \
		.
	qemu-img convert -f raw -O qcow2 build/system.raw build/podvm-ubuntu-$(DISTRO_ARCH).qcow2
endif

PHONY: image-container
image-container:
	@echo "Building podvm container image..."
	cd .. && docker buildx build \
		-t $(PODVM_CONTAINER_NAME):$(PODVM_TAG) \
		-t $(PODVM_CONTAINER_NAME):latest \
		-f podvm/Dockerfile.podvm_docker_provider .

.PHONY: podvm-byom-binaries-image
podvm-byom-binaries-image:
	@echo "Building BYOM binaries image..."
	docker buildx build \
		-t $(PODVM_BYOM_BINARIES_IMAGE):$(PODVM_TAG) \
		-t $(PODVM_BYOM_BINARIES_IMAGE):latest \
		--build-arg BINARIES_IMG=$(PODVM_BINARIES_IMAGE) \
		--progress=plain \
		-f Dockerfile.podvm_byom_binaries \
		$(DOCKER_OPTS) \
		..

.PHONY: image-byom-e2e-container
image-byom-e2e-container:
	@echo "Building BYOM podvm container image with SSH support..."
	docker buildx build \
		-t $(PODVM_BYOM_E2E_CONTAINER_NAME):$(PODVM_TAG) \
		-t $(PODVM_BYOM_E2E_CONTAINER_NAME):latest \
		--build-arg BASE_IMAGE=$(PODVM_CONTAINER_NAME):latest \
		-f Dockerfile.podvm_byom_docker_provider .

PHONY: push-image
push-image:
	@echo "Push podvm image to remote repository..."
ifeq ($(SE_BOOT),true)
	docker push $(PODVM_NAME)-se:$(PODVM_TAG)
	docker push $(PODVM_NAME)-se:latest
else
	docker push $(PODVM_NAME):$(PODVM_TAG)
	docker push $(PODVM_NAME):latest
endif

PHONY: push-image-container
push-image-container:
	@echo "Push podvm container image to remote repository..."
	docker push $(PODVM_CONTAINER_NAME):$(PODVM_TAG)

.PHONY: push-podvm-byom-binaries-image
push-podvm-byom-binaries-image:
	@echo "Push BYOM binaries image to remote repository..."
	docker push $(PODVM_BYOM_BINARIES_IMAGE):$(PODVM_TAG)
	docker push $(PODVM_BYOM_BINARIES_IMAGE):latest

.PHONY: push-image-byom-e2e-container
push-image-byom-e2e-container:
	@echo "Push BYOM podvm container image to remote repository..."
	docker push $(PODVM_BYOM_E2E_CONTAINER_NAME):$(PODVM_TAG)

.PHONY: oci-annotation
oci-annotation:
	@value=$$(jq -r -e \
		'.sha256[] | select(.pcr == 11) | .hash' \
		./build/system.measurement.json) || \
		(echo "PCR11 not found in system.measurement.json" >&2; exit 1) && \
	echo "io.systemd.pcr11.sha256=$$value"

PHONY: clean
clean:
	rm -rf ./build
	rm -rf ./resources/binaries-tree
	rm -rf ./resources/binaries-tree-debug
