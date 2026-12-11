FROM golang:1.27.5@sha256:136941523eae697a27517a6ecc060bdb3638096779dc6159a0760eb4f784a0cd AS build
WORKDIR /src
RUN test "$(go env GOVERSION)" = "go1.27.5"
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY packaging/docker/licenses.sh /licenses.sh
RUN sh /licenses.sh
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /peerturn ./cmd/peerturn \
    && mkdir -p /state && chmod 0700 /state && chown 65532:65532 /state

FROM scratch
COPY LICENSE NOTICE /licenses/
COPY --from=build /licenses/ /licenses/
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /peerturn /peerturn
COPY --from=build --chown=65532:65532 /state /var/lib/peerturn
USER 65532:65532
EXPOSE 8443
VOLUME ["/var/lib/peerturn"]
ENTRYPOINT ["/peerturn", "relay", "--config", "/etc/peerturn/relay.toml"]
