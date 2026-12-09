FROM sqlc/sqlc:1.31.1 AS sqlc

FROM golang:1.26-bookworm AS build
COPY --from=sqlc /workspace/sqlc /usr/local/bin/sqlc
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY sqlc.yaml ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN sqlc generate
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /out/bot ./cmd/bot

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/bot /bot
USER 65532:65532
ENTRYPOINT ["/bot"]
