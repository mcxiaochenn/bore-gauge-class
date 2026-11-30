# ---- 构建 ----
FROM golang:1.24-alpine AS build

WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server .

# ---- 运行 ----
FROM alpine:3.21

RUN adduser -D -H -u 10001 app \
 && mkdir -p /data \
 && chown app:app /data
COPY --from=build /out/server /usr/local/bin/server

USER app
WORKDIR /data
ENV ADDR=:8000 \
    DATA_FILE=/data/data.json

EXPOSE 8000
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8000/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/server"]
