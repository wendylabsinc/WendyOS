FROM moby/buildkit:buildx-stable-1@sha256:c5f8862f52499773af85bc07695b2379ef08e8002352b0df2c4864c91d78dabe AS buildkit
FROM python:3.13-slim@sha256:e48f59cdba69a3cbd9ed2cf0f348d90d45a8d350d98134cf1070bc106ee9ed90
RUN apt-get update && apt-get install --no-install-recommends -y \
    containerd runc iptables iproute2 util-linux ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=buildkit /usr/bin/buildctl /usr/local/bin/buildctl
COPY --from=buildkit /usr/bin/buildkitd /usr/local/bin/buildkitd
COPY --chmod=0555 preflight.py /usr/local/libexec/agentvm-preflight.py
COPY --chmod=0555 entrypoint.sh /usr/local/bin/agentvm-entrypoint
ENTRYPOINT ["/usr/local/bin/agentvm-entrypoint"]
