# syntax=docker/dockerfile:1
FROM swift:6.3.2-noble AS build
WORKDIR /build
COPY Package.swift Package.resolved ./
COPY Sources ./Sources
COPY Tests ./Tests
RUN --mount=type=cache,target=/root/.cache/org.swift.swiftpm \
    --mount=type=cache,target=/build/.build \
    swift build -c release --jobs 2 --product ThermalNotify --force-resolved-versions \
    && mkdir -p /out && cp /build/.build/release/ThermalNotify /out/ThermalNotify

FROM swift:6.3.2-noble-slim AS swift-runtime
FROM ros:jazzy-ros-base AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
    ros-jazzy-rmw-fastrtps-cpp ros-jazzy-sensor-msgs \
    libcurl4t64 libxml2 libatomic1 libsqlite3-0 libzstd1 libncurses6 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=swift-runtime /usr/lib/swift /usr/lib/swift
ENV LD_LIBRARY_PATH=/usr/lib/swift/linux
COPY --from=build /out/ThermalNotify /ThermalNotify
COPY Tools/sensor_source.py /app/sensor_source.py
ENTRYPOINT ["/ros_entrypoint.sh"]
CMD ["python3", "-u", "/app/sensor_source.py", "/ThermalNotify"]
