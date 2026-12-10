FROM python:3.12-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64
RUN apt-get update && apt-get install -y --no-install-recommends libportaudio2 libasound2-plugins libglib2.0-0 \
    && rm -rf /var/lib/apt/lists/*
COPY requirements.lock /tmp/requirements.lock
RUN pip install --no-cache-dir --require-hashes -r /tmp/requirements.lock
COPY wendy-perception /usr/local/bin/wendy-perception
COPY media /opt/wendy/media
COPY inference /opt/wendy/inference
COPY wendyframes.py /opt/wendy/wendyframes.py
COPY config /etc/wendy-perception
ENV PYTHONPATH=/opt/wendy:/opt/wendy/inference \
    PYTHONUNBUFFERED=1 HF_HOME=/data/models TOKENIZERS_PARALLELISM=false \
    OMP_NUM_THREADS=2 OPENBLAS_NUM_THREADS=1 \
    CUDA_MODULE_LOADING=LAZY CUDA_CACHE_PATH=/data/cuda-cache CUDA_CACHE_MAXSIZE=536870912
USER 0
ENTRYPOINT ["/usr/local/bin/wendy-perception"]
