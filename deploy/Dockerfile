# Build stage.
FROM golang:1.26-alpine AS build

WORKDIR /src

# Copy manifests first so dependency download is cached independently of source
# changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG TARGET=gateway

# CGO_ENABLED=0 produces a fully static binary, which is what allows the
# runtime stage to be `scratch` (ADR-0015: static artifact, fast start, minimal
# attack surface).
RUN CGO_ENABLED=0 go build \
      -trimpath \
      -ldflags "-s -w -X github.com/PrasanBora/llm-inference-gateway/internal/ingress.Version=${VERSION}" \
      -o /out/app ./cmd/${TARGET}

# Runtime stage.
#
# `scratch` carries no shell, no package manager, and no libc — nothing for an
# attacker to pivot to if they achieve execution. TLS root certificates are the
# one thing genuinely required, for verified outbound TLS to providers
# (14-security §8).
FROM scratch

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /out/app /app

# Run unprivileged. 65532 is the conventional "nonroot" uid; scratch has no
# /etc/passwd, so the numeric form is required.
USER 65532:65532

EXPOSE 8080

ENTRYPOINT ["/app"]
