FROM nginx:1.28-alpine@sha256:1be286f7dd7d6e6be04f46e8df36d0084b05aa3d7fd3c6ebda3e1eff4e5b665d
COPY bridge.conf ingress.conf proxy.conf routes.conf /etc/pair-client/
COPY start.sh /opt/pair-client/start.sh
ENV PAIR_CLIENT_MODE=ingress
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["sh", "/opt/pair-client/start.sh", "health"]
STOPSIGNAL SIGQUIT
ENTRYPOINT ["sh", "/opt/pair-client/start.sh"]
