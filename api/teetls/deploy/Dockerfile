# Build with 0g-serving-broker/api as the context.
FROM golang:1.25.5-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY common/ common/
COPY teetls/ teetls/
RUN CGO_ENABLED=0 go build -trimpath -mod=readonly -o /out/ ./teetls/cmd/...
# The build context includes only operator-supplied production routes.
ARG ROUTES=teetls/deploy/production/line.json
RUN test "$(dirname "$ROUTES")" = teetls/deploy/production && test -f "$ROUTES" && cp "$ROUTES" /routes.json
FROM debian:bookworm-slim
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/ /usr/local/bin/
COPY --from=build /routes.json /etc/teetls/routes.json
ENV ZG_TEETLS_CONFIG=/etc/teetls/routes.json
CMD ["/usr/local/bin/shell"]
