.DEFAULT_GOAL := help

SRC_DIR := src

.PHONY: generate manifests related-images kustomize-manifests bundle bundle-validate bundle-build verify-generated crd-upgrade-check fmt vet lint lint-fix test build docker-build clean help

generate manifests related-images kustomize-manifests bundle bundle-validate bundle-build verify-generated crd-upgrade-check fmt vet lint lint-fix test build docker-build clean:
	$(MAKE) -C $(SRC_DIR) $@

help:
	$(MAKE) -C $(SRC_DIR) help
