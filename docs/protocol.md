# Protocol: ugs

## Hosts

Unity hostnames the service answers. The first six were measured on Gang Beasts v1.28.1 (see Captures below); `matchmaker` was seen resolving in the Harbor sweep of 2026-11-03. Any other host gets `404 unknown host`.

- `player-auth.services.api.unity.com`: anonymous sign-in, session refresh, external-token (every console is a new anonymous player), link/unlink, `GET /v1/users/{id}`. The idToken is an HS256 JWT (`sub` = player id) the other hosts check as `Authorization: Bearer`.
- `lobby.services.api.unity.com`: `/v1` direct routes and `/v1/lobbies` (plus `/lobby/v1`): create (128-bit unpadded base64url 22-char ID when omitted, matching Unity Lobby and Switch's 22-byte invitation buffer), get, update, delete, heartbeat, join by id/code, quickjoin, query, player update/leave. `isPrivate` hides lobbies from `query` and `quickjoin` while allowing `JoinLobbyById` (platform invites carry `lobbyId` without `lobbyCode`) and `JoinLobbyByCode`; password-protected lobbies (`hasPassword: true`) enforce `password` on join. Error replies include Unity's numeric `code` field (`16000` validation, `16001` lobby not found, `16004` full, `16005` locked, `16007` already exists, `16009` wrong password, `16403` forbidden). Partial lobby and player updates ignore explicit JSON `null` on optional scalar fields (`name`, `isPrivate`, `isLocked`, `allocationId`, `connectionInfo`) and always return concrete booleans for `isPrivate`, `isLocked`, and `hasPassword`. Lobbies without a heartbeat for 60 s drop out of queries.
- `relay-allocations.services.api.unity.com`: `POST /v1/allocate` (201), `POST /v1/joincode` (200), `POST /v1/join` (200), `GET /v1/regions` (200). 503 until `UGS_RELAY_HOST` is set. Allocations issue 16-byte UUID `allocationIdBytes`, 16-byte `connectionData`, and 64-byte HMAC keys, and advertise `udp` and `dtls` endpoints on `UGS_RELAY_PORT` with `secure: false` so clients use plain UDP with HMAC-SHA256 `BIND` authentication. `POST /v1/join` issues a distinct client `allocationId`, `connectionData`, and 64-byte `key`, alongside the host's `connectionData` as `hostConnectionData`.
- `qos-discovery.services.api.unity.com`: `GET /v1/servers`, `GET /v1/services/{service}/servers`, `GET /v1/qos-servers` (200). Advertises `endpoints: ["<UGS_RELAY_HOST>:<UGS_QOS_PORT>"]` for UDP QoS latency probing; 503 until `UGS_RELAY_HOST` is set.
- `matchmaker.services.api.unity.com`: `/v1|v2/tickets` create, poll, delete. Two or more waiting tickets of a queue (or one waiting 20 s) form a match whose assignment is the relay endpoint.
- `wire.unity3d.com`: RFC 6455 WebSocket (`/v2/ws`, Centrifuge v4 JSON protocol) for lobby event subscriptions (`lobby-<id>`), broadcasting real-time `WireMessage` (`LobbyPatches`) `push.pub` frames on player joins, player updates, lobby updates, departures, and lobby deletion; plain HTTP POSTs are accepted and dropped (204).
- `multiplay.services.api.unity.com`: `GET /v1/fleets/{fleetId}/qos-regions` (200 JSON array); dedicated server allocation endpoints remain unserved (404, logged).

## UDP transports

When `UGS_RELAY_HOST` is set, `ugsd` runs two UDP listeners alongside the HTTP server (wire layouts verified against Unity's public Relay message protocol documentation and Gang Beasts v1.28.1):

- **Unity QoS UDP (`UGS_QOS_PORT`, default `37001`)**:
  - Request: `[0] = 0x59`, `[1] = version<<4 | flowControl` (version `0`), `[2] = len(title)+1`, `[3..3+T-1] = title` (`T = max(0, [2]-1)`), followed by 1-byte `sequence`, 2-byte little-endian `identifier`, and 8-byte little-endian `timestamp`.
  - Response (13 bytes): `[0] = 0x95`, `[1] = 0x00` (version `0`, no flow-control backoff), `[2] = sequence`, `[3..4] = identifier` (LE), `[5..12] = timestamp` (LE).
- **Unity Relay UDP (`UGS_RELAY_PORT`, default `37000`)**:
  - Every packet begins with the 4-byte header `[0xDA, 0x72, 0x00, type]`:
    - `0` (`Bind`, client -> server): `acceptMode(1) || nonce(2 LE) || connDataLen(1) || connData(L) || hmacSHA256(32)` computed with the 64-byte allocation key over all bytes preceding the HMAC. Validated binds reply with 4-byte `BindReceived` (`[0xDA, 0x72, 0x00, 0x01]`).
    - `2` (`Ping`, bidirectional, 22 bytes): `fromAllocID(16) || seq(2)`. Refreshes server idle tracking and echoes back to keep client receive timers alive.
    - `3` (`ConnectRequest`, client -> server): `fromAllocID(16) || toConnDataLen(1) || toConnData(L)`. Links the requesting client to the bound target host and replies to the requester with 36-byte `Accepted` (`[0xDA, 0x72, 0x00, 0x06] || hostAllocID(16) || clientAllocID(16)`).
    - `10` (`Relay`, bidirectional): `fromAllocID(16) || toAllocID(16) || dataLen(2 BE) || payload(dataLen)`. Forwarded verbatim between linked bound peers.
    - `9` (`Disconnect`, bidirectional, 36 bytes): `fromAllocID(16) || toAllocID(16)`. Removes the peer link and forwards to the target peer.
    - `11` (`Close`, client -> server, 20 bytes): `allocID(16)`. Unbinds the sender and sends `Disconnect` to its linked peers.
    - `12` (`Error`, server -> client, 21 bytes): `allocID(16) || errorCode(1)`.

## Status of the shapes

REST routes, HTTP status codes, Wire WebSocket framing, QoS UDP probe framing, and Unity Relay UDP framing have been verified against Gang Beasts v1.28.1 and Unity's public documentation. Any unserved HTTP path answers 404 and is logged by shape (`ugs unserved`: host, method, path shape, query key names).

## Captures

Sources are our own captures (Harbor desktop, owner's title builds) and Unity's public REST
documentation; no Unity SDK source of any form was used (`CLEANROOM.md`). Raw logs stay outside
every repository.

**Gang Beasts v1.28.1 online boot (2026-10-13)**, title `0100D58012E12000`, version 786432. First
title; UGS-only.

- It resolves six Unity hostnames in this order, all to real Unity addresses (none in the OpenPak
  redirect profile, so no OpenPak service was in the path): the six listed under Hosts.
- It opens one TLS connection per hostname through the console's system `ssl` service (not a
  bundled TLS stack), with no handshake failure, then UDP datagram sockets consistent with relay
  transport.
- No `g<id>-lp1.s.n.srv.nintendo.net` dial exists in the run: the linked NEX 4.6.7 / Pia 5.45.0
  SDKs carry no live login on this title.
- Static cross-check of the client binary (same version): managed `Coatsink.UnityServices.
  Authentication / .Matchmaking / .QoS`, `Unity.Services.Matchmaker / .Multiplay / .Relay`,
  `RelayServerEndpoint`; no PRUDP access-key literal and no server-ID login pair in the native
  binary.
- Sending an invite ends in a guest memory fault (`HW.Memory Unmapped`) and the application exits
  to HOME. No network error precedes it; the invite UI path is untraced and the cause unknown.
