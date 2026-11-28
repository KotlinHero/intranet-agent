# 只能交叉编译出 Windows 产物；不要在本项目里引入 cgo。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build build386 vet fmt clean

build:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/intranet-agent.exe ./cmd/agent

build386:
	CGO_ENABLED=0 GOOS=windows GOARCH=386 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/intranet-agent-386.exe ./cmd/agent

vet:
	go vet ./...

fmt:
	gofmt -l -w .

clean:
	rm -rf dist
