# Changelog

## v0.5.0 — 2026-12-01

- **Unity SDK status codes, response schemas, and Wire WebSocket verified against Gang Beasts v1.28.1 IL2CPP (`openpak/prds#55`):**
  - `lobby.services.api.unity.com`:
    - `POST /v1/create` now returns HTTP **`201`** (the SDK's `LobbyApiClient.CreateLobbyAsync` `statusCodeToTypeMap` maps only `"201"` to `Lobby`; returning `200` threw `KeyNotFoundException`, leaving `m_CurrentLobby == null` and surfacing `PLATFORM_ERROR_LOBBY_CREATE_INVALID` / `"Created Party Is Invalid."`).
    - `POST /v1/{id}/tokens` now accepts `List<TokenRequest>` and returns `Dictionary<string, TokenData>` (`{"wireJoin":{"tokenValue":...,"uri":"lobby-<id>"}}`).
    - Added `POST /v1/{id}` (and `/v1/lobbies/{id}`, `/lobby/v1/lobbies/{id}`) for `UpdateLobbyAsync`, fixed `joinbycode`/`createorjoin`/`lobbies/join` double-reading `r.Body` (which silently dropped joining `player.data`), and changed `updateLobby`/`updatePlayer` `data` updates to patch-merge keys instead of replacing the map (preserving `Crossplay` when `RelayJoinCode` is set and `DisplayName`/`PlatformType`/`PlatformId` on heartbeat pings).
    - Standardized lobby/player timestamps to millisecond ISO-8601 (`2006-01-02T15:04:05.000Z`).
  - `player-auth.services.api.unity.com`: added top-level `"userId"` to `SignInResponse` (read by `AuthenticationServiceInternal.CompleteSignIn` into `PlayerIdComponent`) and `"aud": ["upid:openpak", "envId:production"]` to minted JWTs.
  - `wire.unity3d.com`: added RFC 6455 WebSocket upgrade + Centrifuge v4 JSON protocol (`connect`, `subscribe`, `unsubscribe`, `ping`, 25 s server keepalive) for `wss://wire.unity3d.com/v2/ws` lobby event subscriptions, with `http.Hijacker` pass-through on `statusWriter`.
  - `relay-allocations.services.api.unity.com`: `POST /v1/allocate` now returns HTTP **`201`** with canonical UUID `allocationId` (matching 16-byte `allocationIdBytes`), required `reliable: false` on `RelayServerEndpoint`, and required `meta`/`links`/`data` envelope fields.
  - `qos-discovery.services.api.unity.com`: added required `"region"` (and `"services"`) field to `QosServer`/`QosServiceServer` items.
  - `multiplay.services.api.unity.com`: `GET /v1/fleets/{fleetId}/qos-regions` now returns a top-level JSON array of `MultiplayQoSRegions` (`MultiplayRegionId`, `MultiplayRegionName`, `QoSRegionId`).
  - `matchmaker.services.api.unity.com`: `POST /v1|v2/tickets` returns HTTP **`201`**, `GET /v1|v2/tickets/status?id=...` returns top-level `MultiplayAssignment` (`assignmentType`, `status`, `ip`, `port`, `matchId`, `message`), and added `DELETE /v1|v2/tickets?id=...` returning HTTP **`200`**.

## v0.4.0 — 2026-11-30

- **Unity SDK v1/v2 routes measured from Gang Beasts v1.28.1 (`openpak/prds#55`):**
  - `lobby.services.api.unity.com`: added direct `/v1/*` routes alongside `/v1/lobbies/*` and `/lobby/v1/lobbies/*` — `POST /v1/create`, `POST /v1/createorjoin`, `POST /v1/joinbycode`, `GET /v1/joined`, `GET /v1/hosted`, `POST /v1/query`, `POST /v1/quickjoin`, `GET|PUT|DELETE /v1/{id}`, `POST /v1/{id}/heartbeat`, `POST /v1/{id}/join`, `POST /v1/{id}/reconnect`, `POST|GET /v1/{id}/tokens` & `/v1/{id}/token`, and `POST|PUT|DELETE /v1/{id}/players/{pid}`; added `upid` and `environmentId` to lobby responses. Fixes the live "Created Party Is Invalid." failure caused by `POST /v1/create` returning 404.
  - `matchmaker.services.api.unity.com`: added `GET /v1|v2/tickets/status?id=<id>` returning `TicketStatusResponse` (`type: "MultiplayAssignment"`, `value: {status, matchId, ip, port}`) alongside the existing `GET /v1|v2/tickets/{id}` shape.
  - `relay-allocations.services.api.unity.com`: added `POST /v1/allocate` and `POST /v1/joincode` aliases alongside `/v1/allocations` and `/v1/join-codes`.
  - `qos-discovery.services.api.unity.com`: added `GET /v1/servers` and `GET /v1/services/{service}/servers` alongside `GET /v1/qos-servers`.
  - `multiplay.services.api.unity.com`: added `GET /v1/fleets/{fleetId}/qos-regions`.
  - Extracted `serve.Store` interface and added in-memory unit test `TestUnitySDKRoutes` covering all SDK endpoints without requiring an external Postgres instance.

## v0.3.0 — 2026-11-04

- Account erasure (prds#120): `DELETE /internal/accounts/{account_id}/data` on the health listener (22681; `Authorization: Bearer $ACCOUNT_ERASE_KEY`, unset = 503) answers `{"service":"ugs","rows":0}` and logs `account erased`. It is a deliberate no-op: every console signs in anonymously and gets a random player id, and no table has an account, BAAS or console id, so nothing can be tied to an OpenPak account (sessions, lobbies, tickets and allocations expire via Sweep).

## v0.2.0 - 2026-11-04
- ugs now answers the Unity hostnames itself instead of tapping them to Unity: anonymous player-auth, lobby, matchmaker tickets, relay allocations, qos-discovery and the wire sink, all stored in Postgres (`UGS_DATABASE_URL`, schema `ugs`). Forward mode, `-mode`, the connectivity flags and the per-request httplog are gone; each request logs host, method, path shape, status and ms.
- Release workflow added (tag builds `ghcr.io/openpak/ugs`).
- Shapes follow Unity's public docs and are unchecked against the game; the relay transport awaits a capture (docs/protocol.md).


## v0.1.0 — 2026-11-03
- Per-request logging: one slog line per HTTP request (method, path, status, ms) on stderr via internal/httplog. Query strings, headers and bodies are never logged; /healthz and /metrics are skipped.

