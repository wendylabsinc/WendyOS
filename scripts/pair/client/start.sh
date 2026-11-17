#!/bin/sh
set -eu
case "${PAIR_CLIENT_MODE:-}" in
    bridge|ingress) ;;
    *) echo 'PAIR_CLIENT_MODE must be bridge or ingress' >&2; exit 1 ;;
esac
if [ "${1:-}" = health ]; then
    kill -0 "$(cat /tmp/nginx.pid)"
    if [ "$PAIR_CLIENT_MODE" = bridge ]; then
        test -S /client/api.sock
    else
        wget -q -O /dev/null http://127.0.0.1:8080/healthz
    fi
    exit
fi
if [ "$PAIR_CLIENT_MODE" = bridge ]; then
    mkdir -p /client
    chown root:nginx /client
    chmod 2770 /client
fi
# The shared directory and socket are accessible only to root and nginx's group.
umask 007
exec nginx -c "/etc/pair-client/$PAIR_CLIENT_MODE.conf" -g 'daemon off;'
