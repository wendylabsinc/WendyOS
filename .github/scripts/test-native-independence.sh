#!/bin/bash
# Exercise platform-selected imports without changing the working tree.
set -euo pipefail
cd "$(dirname "$0")/../.."
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/.github/scripts"
cp .github/scripts/check-native-independence.sh "$fixture/.github/scripts/"
cd "$fixture"
echo 'module github.com/wendylabsinc/wendy' > go.mod
for pkg in shared/lib native/leaf cli/leaf; do
    mkdir -p "go/internal/$pkg"
    echo 'package fixture' > "go/internal/$pkg/base.go"
done
for pair in android:native windows:cli; do
    os=${pair%:*}
    dep=github.com/wendylabsinc/wendy/go/internal/${pair#*:}/leaf
    file=go/internal/shared/lib/import_$os.go
    printf 'package fixture\nimport _ "%s"\n' "$dep" > "$file"
    if bash .github/scripts/check-native-independence.sh deps > log 2>&1; then
        echo "Accepted forbidden $os dependency" >&2
        exit 1
    fi
    grep -F "on $os/" log
    grep -Fx "$dep" log
    rm "$file"
done
