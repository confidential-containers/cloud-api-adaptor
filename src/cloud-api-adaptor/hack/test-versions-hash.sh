#!/bin/bash
# Regression test for #1687: Makefile.defaults must compute VERSIONS_HASH on
# hosts without GNU sha256sum (macOS ships shasum, not sha256sum).
set -eu

here="$(cd "$(dirname "$0")/.." && pwd)"
shim="$(mktemp -d)"
trap 'rm -rf "$shim"' EXIT

# yq is required by Makefile.defaults; a stub that reports the expected major
# version and returns a non-empty value for every query is enough here.
cat > "$shim/yq" <<'EOF'
#!/bin/sh
case "$1" in
  --version) echo "yq (https://github.com/mikefarah/yq/) version v4.35.1" ;;
  *) echo "stub" ;;
esac
EOF

# Simulate macOS: sha256sum is not installed.
cat > "$shim/sha256sum" <<'EOF'
#!/bin/sh
echo "sha256sum: command not found" >&2
exit 127
EOF
chmod +x "$shim/yq" "$shim/sha256sum"

# Simulate macOS shasum output while avoiding dependence on a host checksum tool.
cat > "$shim/shasum" <<'EOF'
#!/bin/sh
printf '%064d  %s\n' 0 "$2"
EOF
chmod +x "$shim/shasum"

hash="$(cd "$here" && PATH="$shim:$PATH" make -s -f - print-VERSIONS_HASH <<'EOF'
include Makefile.defaults
print-%:
	@echo $($*)
EOF
)"

if ! printf '%s' "$hash" | grep -Eq '^[0-9a-f]{64}$'; then
	echo "VERSIONS_HASH is empty or invalid without sha256sum: '$hash'" >&2
	exit 1
fi
echo "VERSIONS_HASH OK: $hash"

# Simulate a host where neither checksum utility can calculate a hash.
cat > "$shim/shasum" <<'EOF'
#!/bin/sh
echo "shasum: command not found" >&2
exit 127
EOF
chmod +x "$shim/shasum"

if failure="$(cd "$here" && PATH="$shim:$PATH" make -s -f - print-VERSIONS_HASH 2>&1 <<'EOF'
include Makefile.defaults
print-%:
	@echo $($*)
EOF
)"; then
	echo "expected Makefile.defaults to fail when no checksum utility is available" >&2
	exit 1
fi

if ! printf '%s' "$failure" | grep -Fq 'failed to compute VERSIONS_HASH: install sha256sum or shasum'; then
	echo "Makefile.defaults failed without a clear checksum utility diagnostic: $failure" >&2
	exit 1
fi
echo "missing checksum utility fails with a clear diagnostic"
