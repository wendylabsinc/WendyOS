# ARM64 manifests verified against the official NVIDIA Docker Hub repository.
FROM docker.io/nvidia/cuda:12.6.3-devel-ubuntu22.04@sha256:12cf7fda869f87f821113f010ee64b3a230a3fed2a56fb6d3c93fb8a82472816 AS build
RUN test "$(uname -m)" = aarch64
RUN apt-get update && apt-get install -y --no-install-recommends git cmake ninja-build g++ ca-certificates && rm -rf /var/lib/apt/lists/*
WORKDIR /src
RUN git init . && git remote add origin https://github.com/ggml-org/llama.cpp.git \
 && git fetch --depth 1 origin cd959bae99ff4bed22bef2604f45241c09bbb8c8 \
 && git checkout --detach FETCH_HEAD \
 && test "$(git rev-parse HEAD)" = cd959bae99ff4bed22bef2604f45241c09bbb8c8
# Orin has SM87. Do not inherit a prebuilt Thor/SBSA kernel selection.
RUN cmake -S . -B build -G Ninja -DCMAKE_BUILD_TYPE=Release \
 -DGGML_CUDA=ON -DCMAKE_CUDA_ARCHITECTURES=87-real -DGGML_NATIVE=OFF \
 -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_APP=OFF \
 -DLLAMA_BUILD_UI=OFF -DLLAMA_OPENSSL=OFF \
 && cmake --build build --target llama-server -j 4 \
 && cuobjdump --list-elf build/bin/libggml-cuda.so | tee /tmp/cuda-elfs \
 && grep -q sm_87 /tmp/cuda-elfs

FROM docker.io/nvidia/cuda:12.6.3-runtime-ubuntu22.04@sha256:77e5fa9d1849bdba5a340be90d8ca30fb13d8f62fb433b1fa9d2903bb7a68498
RUN apt-get update && apt-get install -y --no-install-recommends python3 ca-certificates libgomp1 && rm -rf /var/lib/apt/lists/*
COPY --from=build /src/build/bin/llama-server /src/build/bin/*.so* /opt/llama/
ENV LD_LIBRARY_PATH=/opt/llama:/usr/local/cuda/lib64:/usr/local/nvidia/lib:/usr/local/nvidia/lib64
WORKDIR /opt/inference
COPY serve.py pins.json ./
ENTRYPOINT ["python3", "-u", "/opt/inference/serve.py"]
