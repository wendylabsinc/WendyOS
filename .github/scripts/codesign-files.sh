#!/usr/bin/env bash
# Signs each file listed in FILES (one path per line) with the Wendy code-signing
# service: an ML-DSA and an ECDSA signature over the file's SHA-384, saved as
# detached CMS next to it (<file>.mldsa.p7s, <file>.ecdsa.p7s). Prints each
# signature path. curl retries rate limits and transient server errors a bounded
# number of times; any other failure exits nonzero so nothing ships unsigned.
#
# Env: FILES; CODESIGN_URL (the sign/blob endpoint); CODESIGN_TOKEN (the job's
# OIDC token). The token goes to curl on stdin, never in argv or the log.
set -euo pipefail
: "${FILES:?}" "${CODESIGN_URL:?}" "${CODESIGN_TOKEN:?}"

while IFS= read -r file; do
  [ -n "$file" ] || continue
  digest="$(sha384sum < "$file" | cut -d' ' -f1)"
  for pair in mldsa:ml-dsa ecdsa:ecdsa; do
    suffix="${pair%%:*}" algorithm="${pair#*:}"
    body="$(jq -nc --arg digest "$digest" --arg algorithm "$algorithm" \
      '{digest: $digest, digest_alg: "sha384", format: "cms", request_timestamp: true, algorithm: $algorithm}')"
    if ! response="$(printf 'Authorization: Bearer %s\n' "$CODESIGN_TOKEN" |
        curl -sS --fail-with-body --retry 5 --retry-max-time 120 --max-time 60 \
          -H @- --json "$body" "$CODESIGN_URL")"; then
      echo "::error::signing $file ($algorithm) failed: $response" >&2
      exit 1
    fi
    jq -er 'select(.format == "cms" and (.envelope | length > 0)) | .envelope' <<< "$response" | base64 -d > "$file.$suffix.p7s"
    echo "$file.$suffix.p7s"
  done
done <<< "$FILES"
