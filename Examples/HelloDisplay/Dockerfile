FROM debian:trixie-slim

# cage is the compositor. The base image has no fonts, and the page needs one.
RUN apt-get update && apt-get install -y --no-install-recommends \
    cage \
    chromium \
    fonts-dejavu-core \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY index.html start.sh ./
RUN chmod +x start.sh

CMD ["/app/start.sh"]
