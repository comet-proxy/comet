# syntax=docker/dockerfile:1
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /comet . \
 && apk add --no-cache ca-certificates

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /comet /comet
ENV COMET_LISTEN=0.0.0.0:8787 \
    COMET_TOKENS_FILE=/data/tokens \
    GOMEMLIMIT=384MiB
VOLUME /data
EXPOSE 8787
USER 65534:65534
ENTRYPOINT ["/comet"]
CMD ["serve"]
