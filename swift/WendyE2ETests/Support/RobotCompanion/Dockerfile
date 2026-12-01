FROM docker.io/library/python@sha256:d85015f061f0c189e6cc615135bf107d344b9eedcfaaf9d13c45aca0377c6a35
WORKDIR /app
COPY wheels/ /wheels/
COPY requirements.lock .
RUN --network=none python -m pip install --no-cache-dir --no-index --find-links=/wheels --require-hashes -r requirements.lock
COPY main.py .
ENV PYTHONUNBUFFERED=1
EXPOSE 8091
CMD ["python", "main.py"]
