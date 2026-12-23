#!/bin/bash
set -eu
cd "$(dirname "$0")"
config=Sources/Viewer/Deployment.json
if [[ ! -f "$config" ]]; then
    exec xcodegen generate
fi

# Derive the associated domain from the same callback that the app will use.
redirect=$(plutil -extract redirect raw -expect string "$config")
label='[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?'
if ! [[ "$redirect" =~ ^https://($label\.)+$label/auth/callback$ ]]; then
    echo 'Deployment.json needs an HTTPS /auth/callback URL with a lowercase domain.' >&2
    exit 1
fi
for key in auth_base client_id identity_resource identity_endpoint cloud_resource cloud_grpc relay_issuer; do
    if [[ -z "$(plutil -extract settings."$key" raw -expect string "$config" 2>/dev/null)" ]]; then
        echo "Deployment.json needs a nonempty settings.$key string." >&2
        exit 1
    fi
done
host=${redirect#https://}
export ORCHARD_CALLBACK_HOST=${host%%/*}
exec xcodegen generate --spec browser.yml
