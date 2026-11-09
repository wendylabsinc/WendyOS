# CPU/API-only image; both amd64 (GCP) and arm64 (local checks) are in this index.
FROM ghcr.io/open-webui/open-webui:v0.13.3-slim@sha256:8faf917243afee55e042b10ddc08ed6ae6fa9c62522c7e14d81e7cf2922325ae
COPY preflight.py /opt/inference-preflight.py
ENTRYPOINT ["python3", "/opt/inference-preflight.py"]
CMD ["--exec", "bash", "start.sh"]
