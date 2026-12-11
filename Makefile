# 正式版本号是 主.次.修订（不带 v）；不是这个形式的构建不参与自动更新。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed "s/^v//" || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

.PHONY: all web agent client relay relay-image relay-cross test test-all cross clean

all: web agent relay

# 构建前端，产物在 web/dist，由 Go 嵌入。
web:
	cd web && pnpm install --frozen-lockfile && pnpm build

agent:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/webssh-agent ./cmd/agent

client:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/webssh-client ./cmd/client

relay:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/webssh-relay ./cmd/relay

# 本机架构的 Relay 镜像，用来在本地试跑。正式的多架构镜像由 CI 构建。
relay-image:
	docker build --build-arg VERSION=$(VERSION) -t webssh-relay:dev .

# 默认只跑不依赖外部服务的测试，十几秒跑完。
test:
	go vet ./...
	go test -race ./...
	cd web && pnpm typecheck && pnpm test

# 加上要连 Vaultwarden 的集成测试（internal/vault 的 TestIntegrationLifecycle、internal/webapi
# 和 cmd/agent 的全部），要几分钟。需要本机的临时 Vaultwarden 容器，地址在 dev.env 的
# WEBSSH_LOCAL_VW_URL；没有启动时这部分仍然跳过。发布前跑一遍。
# 不带 -race：大文件传输的几个测试在竞争检测下会超时。
test-all:
	go vet ./...
	WEBSSH_INTEGRATION=1 go test ./...
	cd web && pnpm typecheck && pnpm test

# 六个平台的 Agent 和客户端，纯 Go，不用 cgo。
cross:
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' \
			-o dist/webssh-agent-$$os-$$arch$$ext ./cmd/agent || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' \
			-o dist/webssh-client-$$os-$$arch$$ext ./cmd/client || exit 1; \
	done

# 两种架构的 Linux 版 Relay，发布流程用它们直接装镜像（docker build --build-arg BIN=prebuilt）。
relay-cross:
	@for arch in amd64 arm64; do \
		echo "building relay linux/$$arch"; \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' \
			-o dist/relay/webssh-relay-linux-$$arch ./cmd/relay || exit 1; \
	done

clean:
	rm -rf bin dist
