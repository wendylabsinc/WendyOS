FROM python:3.12-slim@sha256:4840d514c583a4d3d8cad3940e68dee6f0f6f3635c12fcd0a3d74c21a5b93a54 AS download
ARG TARGETARCH
COPY fetch.py /fetch.py
RUN python3 /fetch.py "$TARGETARCH" /opt/pair

FROM python:3.12-slim@sha256:4840d514c583a4d3d8cad3940e68dee6f0f6f3635c12fcd0a3d74c21a5b93a54
COPY --from=download /opt/pair /opt/pair
COPY pair.py /opt/pair/pair.py
ENV HOME=/state XDG_CONFIG_HOME=/state/config PYTHONUNBUFFERED=1 \
    PAIR_BIN=/opt/pair PAIR_SOCKET=/run/pair/control.sock PAIR_ENGINE=ollama
WORKDIR /opt/pair
HEALTHCHECK --interval=30s --timeout=20s --start-period=60s --retries=3 \
    CMD ["python3", "/opt/pair/pair.py", "health"]
STOPSIGNAL SIGTERM
ENTRYPOINT ["python3", "/opt/pair/pair.py", "serve"]
