# Build with 0g-serving-broker/api as the context.
FROM golang:1.25.5-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -mod=readonly -o /out/ ./teetls/cmd/...
FROM debian:bookworm-slim
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/ /usr/local/bin/
COPY --chmod=0755 teetls/deploy/broker /usr/bin/broker
ARG ROUTES=teetls/deploy/routes.example.json
COPY ${ROUTES} /etc/teetls/routes.json
ENV ZG_TEETLS_CONFIG=/etc/teetls/routes.json
CMD ["/usr/local/bin/shell"]
