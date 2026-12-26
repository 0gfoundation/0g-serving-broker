# Admin overlay: changing prices and limits without a redeploy

A private (TeeML) deployment runs without the controller: everything that decides where a
prompt goes and who can read it is fixed by the deployment, and changing it is a redeploy.
What still needs to change while the model stays loaded — prices, rate limits, the free-use
whitelist, settlement timing — goes through the **config overlay**: a second config file,
merged over the main one when the process starts, that may contain only allowlisted keys.

The broker serves `GET` / `PUT /v1/admin/overlay` to read and replace it. The broker and the
event service watch the file and restart on a new one. Nothing here needs the docker socket.

Code: `api/inference/config/overlay.go` (allowlist, merge), `overlay_watch.go` (restart on
change), `api/inference/internal/handler/admin_overlay.go` (endpoint, auth).

## What can change

Everything not listed is refused — by the endpoint (400, nothing written) and, if a refused
key reaches the file some other way, by the process at start (it will not run without the
setting rather than silently drop it). A key added to the broker later is not changeable
until it is added to the allowlist.

| Section | Keys |
|---|---|
| `service` | `inputPrice`, `outputPrice`, `inputPriceUSDPerMillionTokens`, `outputPriceUSDPerMillionTokens`, `outputPriceUSDPerImage`, `outputPriceUSDPerSecond`, `priceDenomination`, `enforceMaxCompletionTokens`, `modelInfo`, `ownedBy`, `providerName`, `providerCountry` |
| `service.modelPricing[]` | entries are matched by `model`; an existing model's price fields (as above, without `outputPriceUSDPerImage`), `tiers`, `billing`, `cacheTokenBilling`, `modelInfo`. A model the main config does not have cannot be added. |
| whole sections | `whitelist`, `concurrencyLimit`, `tieredPricing`, `cacheTokenBilling`, `modalityPricing`, `providerHttp`, `chatCacheExpiration`, `interval`, `settlement`, `gasPrice`, `maxGasPrice`, `reconciliation`, `userUsageStats` |
| `overloadGuard` | `enabled`, `maxQueueRequests`, `maxTokenUsage`, `pollInterval`, `retryAfter` (not `metricsUrl`) |

Deliberately not changeable: every upstream and model-identity field (`targetUrl`,
`upstreamModel`, `modelAliases`, `canonicalId`, `providerType`, …), request rewriting
(`injectBodyFields`, `stripBodyFields`, `requestProfile`), `logger`, `database`, `assay`,
`lora`, `zk`, `monitor`, `servingUrl` (on-chain URL — rewriting on-chain URLs was the
2026-11-05 attack), `priceFeed` (source URLs and an API key), `revenueTransfer` (where
earnings go).

A provider with `spml.payout.enabled` bills at its flat on-chain price, so an overlay that
sets `priceDenomination: USD` or enables `tieredPricing` there is refused.

Maps merge key by key; any other value replaces the main config's. `PUT` replaces the
whole overlay: send everything that should stay changed, not just the delta. An empty body
(or `{}`) clears it.

## Deployment wiring

```yaml
  0g-serving-provider-broker:
    environment:
      - CONFIG_OVERLAY_FILE=/etc/overlay/overlay.yaml
      # Literal in the compose file, so the compose hash covers who may change prices.
      # Never put it in the encrypted config.
      - ZG_ADMIN_ADDRESSES=0xAdmin1,0xAdmin2
    volumes:
      - broker-config:/etc/config:ro
      - broker-overlay:/etc/overlay
    restart: unless-stopped

  0g-serving-provider-event:
    environment:
      - CONFIG_OVERLAY_FILE=/etc/overlay/overlay.yaml
    volumes:
      - broker-overlay:/etc/overlay:ro
    restart: unless-stopped

volumes:
  broker-overlay:
```

The endpoint exists only when both `CONFIG_OVERLAY_FILE` and `ZG_ADMIN_ADDRESSES` are set.
On an internet-facing deployment, set `ZG_ADMIN_OVERLAY_SOCKET` on the broker to move the
primary instance's overlay routes to a local Unix socket. The public HTTP listener then
returns 404 for both methods, regardless of the supplied credentials. The socket uses the
same request path and signature checks. Leaving the variable unset preserves the existing
HTTP transport for deployments that still rely on it.

Use a broker-owned ephemeral directory with mode `0700`, mounted only in the broker and
available to authorized CVM operators. For example, in Compose:

```yaml
    environment:
      - ZG_ADMIN_OVERLAY_SOCKET=/run/broker-admin/overlay.sock
    tmpfs:
      - /run/broker-admin:mode=0700
```

For a non-root broker, set the tmpfs ownership to the broker's UID and GID. The socket path
must be absolute. The broker refuses to start if it cannot bind the configured socket. Use
the ephemeral mount so a stale socket from an interrupted process is cleared when the
container restarts. Keep the socket and its directory out of ingress and public sidecars.

Before enabling socket mode, migrate any automation that uses the serving URL. An authorized
operator with root access on the CVM can find the broker container's host PID with
`docker inspect --format '{{.State.Pid}}' <broker-container>` and use the host's HTTP
client with Unix socket support at `/proc/<pid>/root/run/broker-admin/overlay.sock`.
The PID changes after a container restart. Keep signing keys with the existing signer,
and transfer signed requests only over the authorized channel. In a candidate deployment, verify signed
GET and PUT through the private path, unsigned GET returning 401 through the same socket,
both public methods returning 404, and successful inference and quote requests. Enable the
setting for each internet-facing CVM after its operator path is verified.

Use admin keys that are not the contract owner key and not a provider key.

## Authentication

Two headers on every request:

- `X-ZG-Admin-Token`: base64url (no padding) of a JSON object
  ```json
  {"address":"0xAdmin1","method":"PUT","path":"/v1/admin/overlay",
   "bodySha256":"<hex sha256 of the exact request body>",
   "issuedAt":1762850000000,"expiresAt":1762850120000,"nonce":"<random>"}
  ```
  `issuedAt` / `expiresAt` are unix milliseconds; `expiresAt - issuedAt` must be at most
  5 minutes. For `GET` the body is empty (its sha256 is
  `e3b0c442…b855`).
- `X-ZG-Admin-Signature`: EIP-191 `personal_sign` by `address` over the token's JSON bytes
  (the decoded bytes, exactly as encoded), hex with `0x`.

The broker checks the address is listed, the token names this method, path and body, the
time window, the signature, and that the nonce has not been used. Every failure is `401
unauthorized` to the caller, with the reason in the broker log.

## What happens after a PUT

1. The broker merges the overlay with the main config and runs the same validation it runs at
   start; a failure is `400` and nothing is written.
2. The file is replaced atomically and the change is logged (`[ADMIN-OVERLAY] <admin> set
   the overlay (sha256 …): <keys>`). The response is `202` with the sha256 and the keys set.
3. Within ~10 seconds the broker and the event service notice the new file and shut down
   gracefully; `restart: unless-stopped` starts them on it. The broker gives in-flight
   requests 30 seconds — a stream longer than that is cut. The engine keeps running.
4. On start the broker publishes the new prices on-chain as it does on every start.

### The TEE acknowledgement

The contract keeps `teeSignerAcknowledged` across a change of `inputPrice`, `outputPrice` or
`url`, and resets it when `additionalInfo` changes; a TEE provider that is not acknowledged is
not routed until the owner acks it again. `additionalInfo` holds only the signer's identity
(image, verifier, TEE target, provider type). The price shapes — `tieredPricing`,
`cacheTokenBilling`, `modalityPricing` — are served by `GET /v1/models`
(`pricing.tiered_pricing`, `pricing.cache_token_billing`, `pricing.modality_pricing`), so a price
change made through the overlay keeps the acknowledgement. One overlay key still reaches
`additionalInfo`: `service.priceDenomination` on a multi-model provider, where it is published
with the `MultiModel` flag; switching it between NATIVE and USD resets the acknowledgement. The
router reads the price shapes from `/v1/models` (through compute-status, refreshed about every 15
minutes), so a new cache or tier price reaches it within that window.

Brokers before this change published the three shapes in `additionalInfo`: on those, an
overlay that changes any of them resets the acknowledgement and needs a re-ack. The first start
on this version drops them from `additionalInfo`, which also resets it once — upgrade the image
first (an image upgrade needs a re-ack anyway), then use the overlay. On a controller-managed
deployment the controller may publish the new image before the inference server drops the
keys, which resets the acknowledgement twice: re-ack after the inference server's own start-up
write. Rolling back to an older image puts the keys back and resets it again.

## Things to know

- The overlay volume outlives the CVM's restarts and redeploys. A redeploy with a new main
  config still gets the old overlay on top; if the new main config dropped a model the
  overlay names, the broker refuses to start. Clear the overlay (`PUT {}`) before such a
  redeploy, or fold its values into the main config.
- Extra provider instances (`CONFIG_DIR`) do not read the overlay.
- A verifier does not need to know the overlay exists: nothing it can change affects where a
  prompt goes or who can read it.
