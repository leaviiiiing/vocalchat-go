# 多阶段构建：编译阶段用带 Go 的镜像，运行阶段只用极简镜像
FROM golang:1.27-alpine AS builder

WORKDIR /app

# 先拷贝依赖文件并下载，利用 Docker 层缓存（代码变了依赖没变就不重新下载）
COPY go.mod go.sum ./
RUN go mod download

# 再拷贝源码并编译成静态二进制
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /vocalchat-go ./cmd/server

# 运行阶段：alpine + 单个二进制，无 Go 运行时
FROM alpine:3.20

RUN adduser -D -H app
USER app

COPY --from=builder /vocalchat-go /usr/local/bin/vocalchat-go

EXPOSE 8080
ENTRYPOINT ["vocalchat-go"]
