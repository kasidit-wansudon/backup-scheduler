FROM alpine:3.19
WORKDIR /app
COPY scripts/ ./scripts/
COPY config/ ./config/
RUN chmod +x ./scripts/*.sh 2>/dev/null || true
CMD ["/bin/sh"]
