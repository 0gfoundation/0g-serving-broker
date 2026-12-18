# Build with 0g-serving-broker/api as the context.
FROM golang:1.25.5-bookworm@sha256:d9132cce84391efab786495288756d60e1da215b1f94e87860aeefc3d4c45b6d AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY common/ common/
COPY teetls/ teetls/
RUN CGO_ENABLED=0 go build -trimpath -mod=readonly -o /out/ ./teetls/cmd/...
# The build context includes only operator-supplied production routes.
ARG ROUTES=teetls/deploy/production/line.json
RUN test "$(dirname "$ROUTES")" = teetls/deploy/production && test -f "$ROUTES" && cp "$ROUTES" /routes.json
ARG MANAGED=false
RUN mkdir -p /managed/plugins && if [ "$MANAGED" = true ]; then \
    cp teetls/deploy/production/pricing.json /managed/ && \
    if [ -d teetls/deploy/production/plugins ]; then cp teetls/deploy/production/plugins/*.js /managed/plugins/; fi; fi
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/ /usr/local/bin/
COPY --from=build /routes.json /etc/teetls/routes.json
COPY --from=build /managed/ /etc/teetls/
ENV ZG_TEETLS_CONFIG=/etc/teetls/routes.json
CMD ["/usr/local/bin/shell"]
