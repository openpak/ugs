# Deploy: ugs

## Image

Built from `Dockerfile`: `golang:1.27-alpine` compiles `/ugsd` with `CGO_ENABLED=0`, which is copied into `gcr.io/distroless/static` and run as `nonroot:nonroot`. Image `ghcr.io/openpak/ugs`. The image exposes TCP 22680 and 22681 plus UDP 37000 (Unity Relay) and UDP 37001 (Unity QoS), with `/ugsd` as the entrypoint.

## Configuration

Flags: `-addr` (default `:22680`, HTTP; Traefik terminates guest TLS in front) and `-health-addr` (default `:22681`, `/health` pings Postgres). Environment:

| Variable | What |
| --- | --- |
| `UGS_DATABASE_URL` | Postgres DSN (required; schema `ugs`, pool of 2). Everything is stored there: signing key, players, sessions, lobbies, tickets, allocations |
| `UGS_RELAY_HOST` | public IPv4 advertised in Relay allocations, QoS discovery, and matchmaker assignments. When set, `ugsd` binds the Unity Relay and QoS UDP listeners. Unset: allocations and QoS discovery answer 503 and matchmaker tickets stay in progress |
| `UGS_RELAY_PORT` | UDP port for the Unity Relay transport (default `37000` when `UGS_RELAY_HOST` is set) |
| `UGS_QOS_PORT` | UDP port for the Unity QoS latency probe responder (default `37001` when `UGS_RELAY_HOST` is set) |
| `UGS_REGION` | relay region name (default `openpak`) |

Nothing is forwarded to Unity. A host or path that is not served answers 404 and is logged as `ugs unserved` with the path shape and query key names only.

## Build and test

```sh
go build ./...
go test ./...
```

## Publishing

A `v*.*.*` tag publishes `ghcr.io/openpak/ugs:latest` (amd64 and arm64); the box runs it from the quadlet `openpak-ugs` (AutoUpdate=registry). Traefik routes the seven hostnames (SNI) to port 22680 with one OpenPak-CA leaf (`ugs.pem`); the Switch profile lists `.unity.com` and `.unity3d.com` (signed ceiling). To enable Relay and QoS on a host, publish UDP `37000:37000/udp` and `37001:37001/udp` in the container unit, open UDP 37000 and 37001 in the host firewall/NSG, and set `UGS_RELAY_HOST=<public-ipv4>` (optionally `UGS_RELAY_PORT` and `UGS_QOS_PORT`).

## Account erasure

`DELETE /internal/accounts/{account_id}/data` on the health listener (`http://openpak-ugs:22681`, not routed by Traefik), header `Authorization: Bearer <ACCOUNT_ERASE_KEY>`; key unset answers 503. Always answers `{"service":"ugs","rows":0}` and logs one `account erased` line.

Why a no-op: sign-in is anonymous (`POST /v1/authentication/anonymous` and `external-token` both mint a random player id and read no identity from the request); `ugs.players`, `sessions`, `lobbies` (host), `tickets` and `allocations` are keyed by those random ids and have no account, BAAS, console or vendor-account column, so no row can be linked to an OpenPak account. Lobbies expire after 10 minutes idle, tickets and allocations after a day (Sweep).

## Process termination

Send `SIGTERM` or `SIGINT` and allow at least ten seconds before forcing a stop.
Allow active requests up to six seconds to finish. Long-lived connections can close at the deadline.
Check the service logs before retrying interrupted writes.
