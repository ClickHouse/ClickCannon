# Two images are built from this file.
#
#   docker build -t clickcannon .
#       ClickCannon as it has always been packaged: mount a configuration (and
#       data to replay) under /root and name the configuration with --config.
#
#   docker build --target otelsim -t clickcannon-otelsim .
#       The OpenTelemetry simulator, set up through environment variables and
#       running as an unprivileged user: see "Docker" in docs/otelsim/README.md.

FROM golang:1.26-alpine AS builder

RUN apk add --no-cache git

WORKDIR /app

COPY go.mod go.sum ./

RUN go mod download

COPY . .

# The binary is for the platform the image is for. BuildKit names it in these
# two arguments (they must have no default here, or the default wins); a
# builder that does not is building for its own platform.
ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-$(go env GOARCH)} \
    go build -a -installsuffix cgo -trimpath -o clickcannon .

# The simulator. The image has no shell and nothing but the program, its
# default configuration and the certificates TLS needs.
FROM gcr.io/distroless/static-debian13:nonroot AS otelsim

COPY --from=builder /app/clickcannon /usr/local/bin/clickcannon
COPY docker/otelsim/config.yaml docker/otelsim/spec.yaml /etc/clickcannon/
COPY LICENSE /licenses/LICENSE

ENV CLICKCANNON_CONFIG=/etc/clickcannon/config.yaml

ENTRYPOINT ["/usr/local/bin/clickcannon"]

# ClickCannon. This stage is last, so it is what a build without --target
# makes.
FROM alpine:latest

RUN apk --no-cache add ca-certificates

WORKDIR /root/

COPY --from=builder /app/clickcannon .

CMD ["./clickcannon"]
