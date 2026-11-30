#!/bin/bash

set -euo pipefail

# Match the GitHub Actions Ubuntu x86-64 runner and the envtest Kubernetes minor.
tool_dir=$(mktemp -d)
trap 'rm -rf -- "$tool_dir"' EXIT

curl -fsSL --retry 3 -o "$tool_dir/kubectl" \
  https://dl.k8s.io/release/v1.36.2/bin/linux/amd64/kubectl
curl -fsSL --retry 3 -o "$tool_dir/kubectl-kuttl" \
  https://github.com/kudobuilder/kuttl/releases/download/v0.29.0/kubectl-kuttl_0.29.0_linux_x86_64

sha256sum --check <<EOF
1e9045ec32bea85da43de85f0065358529ea7c7a152eca78154fba5b58c27d82  $tool_dir/kubectl
ba782c029e0d09341104905c8254747113a0cb4163d2c366e2a7b2905abe28d4  $tool_dir/kubectl-kuttl
EOF
chmod +x "$tool_dir/kubectl" "$tool_dir/kubectl-kuttl"

# KUTTL supplies its own control plane. Don't inherit a runner's cluster context.
export PATH="$tool_dir:$PATH"
export KUBECONFIG="$tool_dir/kubeconfig"
: > "$KUBECONFIG"
make kuttl
