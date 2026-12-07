# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/quizzer-backend .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata wget \
    && adduser -D -H -u 10001 quizzer \
    && mkdir -p /data/quiz_jsons /data/uploads \
    && chown -R quizzer:quizzer /data

WORKDIR /data
COPY --from=builder /out/quizzer-backend /usr/local/bin/quizzer-backend

USER quizzer

ENV DB_DRIVER=sqlite \
    SQLITE_PATH=/data/quizzer.db \
    QUIZ_JSONS_DIR=/data/quiz_jsons \
    MEDIA_UPLOAD_DIR=/data/uploads \
    DOMAIN=0.0.0.0 \
    PORT=8080 \
    GOMEMLIMIT=700MiB

EXPOSE 8080
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD sh -c 'wget -qO- "http://127.0.0.1:${PORT:-8080}/health" || exit 1'

ENTRYPOINT ["/usr/local/bin/quizzer-backend"]
