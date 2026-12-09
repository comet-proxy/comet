# syntax=docker/dockerfile:1
# The current Go release, as CI and the release workflow use (setup-go "stable"):
# go.mod's "go 1.25" is the oldest toolchain that builds comet, not a pin.
FROM golang:alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /comet ./cmd/comet \
 && apk add --no-cache ca-certificates

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /comet /comet
ENV COMET_LISTEN=0.0.0.0:8787 \
    GOMEMLIMIT=384MiB
EXPOSE 8787
USER 65534:65534
ENTRYPOINT ["/comet"]
CMD ["serve"]
