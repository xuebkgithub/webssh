# WebSSH Relay 的镜像。Relay 是纯 Go 的单个程序，不含前端。
#
# 程序有两种来源，用 BIN 选：
#   build（默认）   在 Docker 里编译。本地 make relay-image 用这个。
#   prebuilt       直接用 dist/relay/ 里事先编好的（make relay-cross）。发布流程用这个，
#                  测试和编译已经在外面做过，这里不再重复，也不用拉 Go 的大镜像。
# 没被选中的那个阶段不会执行。
ARG BIN=build

# 构建阶段跑在构建机自己的架构上，用 Go 交叉编译出目标架构，不需要模拟器。
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/relay ./cmd/relay
COPY internal ./internal
# web/embed.go 不在 Relay 的依赖里，这里不需要前端产物。
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/webssh-relay ./cmd/relay \
 && mkdir -p /out/data && cp /etc/ssl/certs/ca-certificates.crt /out/

# 这个阶段只是借 alpine 的根证书和一个 mkdir，同样跑在构建机自己的架构上。
FROM --platform=$BUILDPLATFORM alpine:3 AS prebuilt
ARG TARGETARCH
COPY --chmod=755 dist/relay/webssh-relay-linux-${TARGETARCH} /out/webssh-relay
RUN mkdir -p /out/data && cp /etc/ssl/certs/ca-certificates.crt /out/

FROM ${BIN} AS bin

# 运行镜像里只有这一个程序和根证书（检查新版本时访问 GitHub 要用）。
FROM scratch
COPY --from=bin /out/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=bin /out/webssh-relay /app/webssh-relay
# 数据目录归运行用户所有，里面是 relay.toml 和运行时的管理套接字 relay.sock。
COPY --from=bin --chown=65532:65532 /out/data /data
ENV WEBSSH_RELAY_DATA=/data \
    WEBSSH_RELAY_LISTEN=0.0.0.0:8080
VOLUME /data
EXPOSE 8080
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s CMD ["/app/webssh-relay", "healthcheck"]
ENTRYPOINT ["/app/webssh-relay"]
