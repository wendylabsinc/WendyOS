FROM python:3.12-slim-bookworm
WORKDIR /app
COPY requirements-perception.txt .
RUN pip install --no-cache-dir --index-url https://download.pytorch.org/whl/cpu torch==2.9.1 torchvision==0.24.1 && pip install --no-cache-dir -r requirements-perception.txt
COPY perception_models.py server.py ./
ENV HF_HOME=/opt/models
RUN python -c 'from perception_models import load_models; load_models(device="cpu")'
ENV HF_HUB_OFFLINE=1
ENTRYPOINT ["python", "/app/server.py"]
