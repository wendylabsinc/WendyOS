FROM ros:humble-ros-base

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update && apt-get install -y --no-install-recommends \
    curl \
    ca-certificates \
    gcc \
    python3-dev \
    python3-pip \
    python3-numpy \
    python3-opencv \
    gstreamer1.0-plugins-base \
    gstreamer1.0-plugins-good \
    gstreamer1.0-plugins-bad \
    gstreamer1.0-libav \
    ros-humble-rmw-cyclonedds-cpp \
    ros-humble-tf2-ros \
    ros-humble-geometry-msgs \
    ros-humble-nav-msgs \
    && rm -rf /var/lib/apt/lists/*

# Pinned CycloneDDS Python binding + Unitree Go2 SDK2 (exact WendyOS RobotNavigation recipe)
RUN set -eu; \
    multiarch="$(dpkg-architecture -qDEB_HOST_MULTIARCH)"; \
    mkdir -p /opt/unitree-cyclonedds; \
    ln -s /opt/ros/humble/include /opt/unitree-cyclonedds/include; \
    ln -s /opt/ros/humble/bin /opt/unitree-cyclonedds/bin; \
    ln -s "/opt/ros/humble/lib/${multiarch}" /opt/unitree-cyclonedds/lib; \
    CYCLONEDDS_HOME=/opt/unitree-cyclonedds \
      pip3 install --no-cache-dir --no-build-isolation --no-binary=cyclonedds 'cyclonedds==0.10.5'

RUN set -eu; \
    curl -fsSL 'https://codeload.github.com/unitreerobotics/unitree_sdk2_python/tar.gz/db9b2d210081387fcd1e7ed9ac4c56a02983bb85' -o /tmp/unitree-sdk.tar.gz; \
    echo 'e08979a5adb827666b3fd0c6f63948aa9182af12f27ab29ac6bc262dc198b2f9  /tmp/unitree-sdk.tar.gz' | sha256sum -c -; \
    mkdir /tmp/unitree-sdk; \
    tar -xzf /tmp/unitree-sdk.tar.gz --strip-components=1 -C /tmp/unitree-sdk; \
    touch /tmp/unitree-sdk/unitree_sdk2py/b2/__init__.py; \
    pip3 install --no-cache-dir --no-deps --no-build-isolation /tmp/unitree-sdk; \
    rm -rf /tmp/unitree-sdk /tmp/unitree-sdk.tar.gz

RUN pip3 install --no-cache-dir kiss-icp

WORKDIR /app
ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1

COPY hesai_node.py explorer.py sport_worker.py imu_worker.py viewer.html /app/

ENTRYPOINT ["/ros_entrypoint.sh", "python3", "/app/hesai_node.py"]
