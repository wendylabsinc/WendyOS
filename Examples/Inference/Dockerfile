# Thor-proven ARM64 runtime; no CUDA compiler or model is downloaded at build.
FROM docker.io/ollama/ollama:0.40.14@sha256:a2be4eed855ab2df84585f25e608fa68088988d2470c14dc736166b4770946c5
RUN apt-get update && apt-get install -y --no-install-recommends python3 ca-certificates && rm -rf /var/lib/apt/lists/*
ENV LD_LIBRARY_PATH=/usr/lib/ollama:/usr/lib/ollama/cuda_v13:/usr/local/nvidia/lib:/usr/local/nvidia/lib64
ENV GGML_BACKEND_PATH=/usr/lib/ollama/cuda_v13/libggml-cuda.so
WORKDIR /opt/inference
COPY serve.py healthcheck.py http_transport.py pins.json ./
HEALTHCHECK --interval=30s --timeout=5s --start-period=300s --retries=3 CMD ["python3", "/opt/inference/healthcheck.py"]
ENTRYPOINT ["python3", "-u", "/opt/inference/serve.py"]
