FROM alpine:3.21

WORKDIR /app

# Docker buildx 会在构建时自动填充这些变量
ARG TARGETOS
ARG TARGETARCH

COPY --chmod=755 doubao-cli-${TARGETOS}-${TARGETARCH} /app/doubao-cli

RUN touch /.doubao-cli-container

ENV GODEBUG=disablethp=1

ENTRYPOINT ["/app/doubao-cli"]
# 运行时请指定参数
# Please specify parameters at runtime.
# eg: docker run doubao-cli -e example.com -t token
CMD ["--help"]
