# === Builder Stage ===
FROM golang:1.25-alpine AS builder

# 默认源 cdn/dl-cdn.alpinelinux.org 在部分网络很慢或不可达；换阿里云镜像再装包
RUN sed -i -E 's#https://(cdn|dl-cdn)\.alpinelinux\.org/(alpine/)?#https://mirrors.aliyun.com/alpine/#g' /etc/apk/repositories && \
    apk add --no-cache gcc musl-dev

WORKDIR /app
ENV GOPROXY=https://goproxy.cn,direct

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=1 go build -ldflags="-s -w" -o chat-server main.go

# === Runner Stage ===
FROM alpine:latest

RUN sed -i -E 's#https://(cdn|dl-cdn)\.alpinelinux\.org/(alpine/)?#https://mirrors.aliyun.com/alpine/#g' /etc/apk/repositories && \
    apk add --no-cache ca-certificates tzdata && \
    adduser -D -H -u 10001 appuser && \
    mkdir -p /app/runtime && \
    chown -R appuser:appuser /app

WORKDIR /app
COPY --from=builder /app/chat-server .

USER appuser
EXPOSE 8765
VOLUME ["/app/runtime"]

CMD ["./chat-server"]