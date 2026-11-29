FROM python:3.12-slim

RUN pip install --no-cache-dir \
    numpy \
    scipy \
    pillow \
    scikit-image \
    trimesh

WORKDIR /app
ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1

COPY server.py /app/server.py

ENTRYPOINT ["python3", "/app/server.py"]
