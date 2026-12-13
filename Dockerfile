# syntax=docker/dockerfile:1

FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/ntbot ./cmd/ntbot

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 -h /nonexistent ntbot
COPY --from=build /out/ntbot /usr/local/bin/ntbot
USER ntbot
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/ntbot"]
CMD ["serve"]
