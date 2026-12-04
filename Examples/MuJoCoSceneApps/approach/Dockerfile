FROM python:3.13-slim@sha256:e48f59cdba69a3cbd9ed2cf0f348d90d45a8d350d98134cf1070bc106ee9ed90
RUN pip install --no-cache-dir Pillow==13.0.0
WORKDIR /app
COPY app.py policy.py ./
USER 65534:65534
ENTRYPOINT ["python3", "-u", "app.py"]
