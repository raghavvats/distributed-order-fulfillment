# Build context is the repository root.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY libs ./libs
COPY infra/payment-provider-stub ./infra/payment-provider-stub
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /out/service ./infra/payment-provider-stub

FROM alpine:3.20
RUN apk add --no-cache ca-certificates wget && adduser -D -u 10001 svc
USER svc
COPY --from=build /out/service /usr/local/bin/service
ENV PORT=8080
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=2s --start-period=10s CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/service"]
