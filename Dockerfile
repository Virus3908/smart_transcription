FROM sqlc/sqlc:1.31.1 AS sqlc

FROM golang:1.26-bookworm AS build
COPY --from=sqlc /workspace/sqlc /usr/local/bin/sqlc
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY Makefile sqlc.yaml ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN make build BINARY=/out/bot

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/bot /bot
USER 65532:65532
ENTRYPOINT ["/bot"]
