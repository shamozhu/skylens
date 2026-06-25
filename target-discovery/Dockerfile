# ---- 构建阶段 ----
# 构建器保持原生架构（M3 上用 ARM64 编译更快），通过 GOARCH=amd64 交叉编译产出 amd64 二进制
FROM golang:1.23-alpine AS builder

WORKDIR /build
COPY go.mod go.sum main.go ./
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOPROXY=https://proxy.golang.org,direct \
    go build -ldflags="-s -w" -o target-discovery .

# ---- 运行阶段 ----
# 目标平台由构建命令 `docker buildx build --platform linux/amd64` 控制
FROM alpine:latest

WORKDIR /app
COPY --from=builder /build/target-discovery .

EXPOSE 8080

CMD ["./target-discovery"]
