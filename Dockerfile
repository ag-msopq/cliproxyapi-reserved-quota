FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY Makefile *.go *.c *.h ./
COPY web/ ./web/
RUN --mount=type=cache,target=/root/.cache/go-build make build-local

FROM scratch
COPY --from=builder /src/dist/reserved-quota.so /
