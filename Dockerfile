FROM golang:1.25-bookworm AS gateway-build
WORKDIR /src
COPY gateway/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/grepai-gateway . \
 && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/grepai-adapter ./adapter/cmd \
 && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/grepai-indexer ./indexer/cmd

# Ollama provides its runtime libraries as well as the binary.
FROM ollama/ollama:0.12.9
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl supervisor && rm -rf /var/lib/apt/lists/*
RUN set -eu; case "$TARGETARCH" in \
  amd64) sha=ea21d0c9324ee41b087b80b5ef528a11996941c712efdeeb9a6dddc8a4691dc6 ;; \
  arm64) sha=12a1d418f4be686273593cdab9f6ee296e5b61a1782b35ebdbb0dca147d0d32d ;; \
  *) echo "unsupported architecture: $TARGETARCH" >&2; exit 1 ;; esac; \
  file="grepai_1.2.0_linux_${TARGETARCH}.tar.gz"; \
  curl -fsSL "https://github.com/yoanbernabeu/grepai/releases/download/v1.2.0/$file" -o /tmp/grepai.tar.gz; \
  echo "$sha  /tmp/grepai.tar.gz" | sha256sum -c -; \
  tar -xzf /tmp/grepai.tar.gz -C /usr/local/bin grepai; rm /tmp/grepai.tar.gz
COPY --from=gateway-build /out/grepai-gateway /usr/local/bin/grepai-gateway
COPY --from=gateway-build /out/grepai-adapter /usr/local/bin/grepai-adapter
COPY --from=gateway-build /out/grepai-indexer /usr/local/bin/grepai-indexer
COPY supervisord.conf /etc/supervisor/conf.d/grepai-engine.conf
ENV OLLAMA_HOST=127.0.0.1:11434 OLLAMA_MODELS=/var/lib/ollama
ENTRYPOINT ["/usr/bin/supervisord", "-n", "-c", "/etc/supervisor/conf.d/grepai-engine.conf"]
