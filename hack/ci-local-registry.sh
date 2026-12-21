#!/usr/bin/env bash
#
# (C) Copyright Confidential Containers Contributors
# SPDX-License-Identifier: Apache-2.0
#
# Start a throwaway, plain-http OCI registry on a CI runner.
#
# The registry's storage is a directory on the host. Archiving that directory
# is enough to hand images over to another job, without credentials for an
# external registry.
#
# Usage: ci-local-registry.sh STORAGE_DIR ADDRESS:PORT

set -euo pipefail

if [ "$#" -ne 2 ]; then
	echo "Usage: $0 STORAGE_DIR ADDRESS:PORT" >&2
	exit 2
fi

mkdir -p "$1"
storage_dir="$(realpath "$1")"
address="$2"
registry_image="${REGISTRY_IMAGE:-docker.io/library/registry@sha256:5632e29d4a6e320ed59c1a137df0eb5180f5902d27f737f7ff0e337b5c4efa04}" # registry:3

# Host networking keeps the registry bound to the given address only and
# avoids docker's forwarding rules, which can block traffic from libvirt VMs.
docker run -d --name ci-local-registry \
	--network host \
	-e "REGISTRY_HTTP_ADDR=${address}" \
	-v "${storage_dir}:/var/lib/registry" \
	"${registry_image}"

for _ in $(seq 30); do
	if curl -fsS -o /dev/null "http://${address}/v2/" 2>/dev/null; then
		echo "Registry is listening on ${address}"
		exit 0
	fi
	sleep 1
done

echo "ERROR: registry did not come up on ${address}" >&2
docker logs ci-local-registry >&2
exit 1
