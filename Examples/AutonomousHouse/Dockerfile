FROM ollama/ollama:0.32.1@sha256:6345fbc18bd73a1e16404be681dbc6fd291a027cab43ed541abe78c4c81051b0 AS inference
# This deployment targets JetPack 7 / CUDA 13. Keep older JetPack runtimes out
# of the final image, where they would consume several gigabytes on the device.
RUN rm -rf /usr/lib/ollama/cuda_jetpack5 /usr/lib/ollama/cuda_jetpack6 /usr/lib/ollama/cuda_v12
FROM moby/buildkit:v0.35.1@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c AS builder
FROM python:3.12-slim AS javascript
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev && pip wheel --no-deps --wheel-dir /wheels quickjs==1.19.4
FROM python:3.12-slim AS localization
RUN apt-get update && apt-get install -y --no-install-recommends g++ libopencv-calib3d-dev
COPY native /native
RUN g++ -std=c++17 -O2 -shared -fPIC -I/usr/include/opencv4 /native/HouseLocalization.cpp -lopencv_calib3d -lopencv_features2d -lopencv_flann -lopencv_imgproc -lopencv_core -o /native/libhouse-localization.so
FROM python:3.12-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates iptables libgl1 libosmesa6 libglib2.0-0 libusb-1.0-0 && rm -rf /var/lib/apt/lists/*
COPY --from=inference /bin/ollama /usr/local/bin/ollama
COPY --from=inference /usr/lib/ollama /usr/lib/ollama
RUN ln -s /usr/lib/ollama /usr/local/lib/ollama
COPY --from=builder /usr/bin/buildkit* /usr/local/bin/
COPY --from=builder /usr/bin/buildctl /usr/local/bin/buildctl
COPY requirements.txt /opt/requirements.txt
COPY --from=javascript /wheels /tmp/wheels
RUN pip install --no-cache-dir -r /opt/requirements.txt mujoco==3.3.7 /tmp/wheels/*.whl && rm -rf /tmp/wheels
RUN apt-get update && apt-get install -y --no-install-recommends libopencv-calib3d-dev && rm -rf /var/lib/apt/lists/* && pip install --no-cache-dir opencv-python-headless==4.12.0.88
RUN pip install --no-cache-dir --index-url https://download.pytorch.org/whl/cu130 torch==2.9.1 torchvision==0.24.1 numpy==2.2.6 && pip install --no-cache-dir --no-deps kornia==0.8.2 kornia-rs==0.1.10 packaging==25.0 https://github.com/cvg/LightGlue/archive/5a650c444718caffc2669dc0094cde908f42dd73.zip
COPY house-agent wendy /usr/local/bin/
COPY house /opt/house
COPY wendy_learning /opt/wendy_learning
COPY recording.desc /opt/recording.desc
COPY camera_runtime.py camera_scorer.py /opt/
COPY camera-model /opt/camera-model
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg && rm -rf /var/lib/apt/lists/*
COPY --from=localization /native/libhouse-localization.so /opt/libhouse-localization.so
COPY site_archive.py /opt/
ENV PYTHONPATH=/opt PYTHONUNBUFFERED=1 BUILDKIT_HOST=unix:///run/buildkit/buildkitd.sock MUJOCO_GL=osmesa OPENBLAS_NUM_THREADS=2 LP_NUM_THREADS=2
WORKDIR /opt
CMD ["python", "-m", "house.launch", "--agent", "/usr/local/bin/house-agent", "--state-dir", "/data"]
