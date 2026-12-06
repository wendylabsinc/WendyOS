FROM python:3.12-slim-bookworm
WORKDIR /app
COPY requirements-perception.txt .
RUN pip install --no-cache-dir --index-url https://download.pytorch.org/whl/cpu torch==2.9.1 torchvision==0.24.1 && pip install --no-cache-dir -r requirements-perception.txt
COPY perception_models.py sam2-revision.txt sam3-revision.txt server.py ./
ENV HF_HOME=/opt/models
RUN python -c 'from perception_models import DETECTOR_MODEL, GroundingDinoDetector; GroundingDinoDetector(DETECTOR_MODEL, "cpu")'
COPY checkpoints/ /opt/models/hub/
ENV HF_HUB_OFFLINE=1
RUN python -c 'from perception_models import SAM2_MODEL, Sam2Segmenter; Sam2Segmenter(SAM2_MODEL, "cpu")'
RUN if [ -d /opt/models/hub/models--facebook--sam3 ]; then python -c 'from perception_models import SEGMENTER_MODEL, Sam3Segmenter; Sam3Segmenter(SEGMENTER_MODEL, "cpu")'; fi
ENTRYPOINT ["python", "/app/server.py"]
