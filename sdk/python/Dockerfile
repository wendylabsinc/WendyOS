FROM python:3.12-slim
WORKDIR /app
COPY pyproject.toml .
COPY wendy_capabilities/ wendy_capabilities/
RUN pip install --no-cache-dir .
COPY example.py .
CMD ["python", "-u", "example.py"]
