package serve

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openpak/ugs/internal/store"
)

type memStore struct {
	key         []byte
	players     map[string]bool
	sessions    map[string]string
	lobbies     map[string]store.Doc
	tickets     map[string]store.Ticket
	allocations map[string]store.Allocation
}

func newMemStore() *memStore {
	return &memStore{
		key:         []byte("test-signing-key-32-bytes-long!!"),
		players:     map[string]bool{},
		sessions:    map[string]string{},
		lobbies:     map[string]store.Doc{},
		tickets:     map[string]store.Ticket{},
		allocations: map[string]store.Allocation{},
	}
}

func (m *memStore) SigningKey(context.Context) ([]byte, error) { return m.key, nil }
func (m *memStore) NewPlayer(context.Context) (string, string, error) {
	p, s := "p"+store.ID(11), store.ID(24)
	m.players[p] = true
	m.sessions[s] = p
	return p, s, nil
}
func (m *memStore) PlayerBySession(_ context.Context, tok string) (string, error) {
	p, ok := m.sessions[tok]
	if !ok {
		return "", store.ErrNotFound
	}
	return p, nil
}
func (m *memStore) PlayerExists(_ context.Context, id string) bool { return m.players[id] }
func (m *memStore) CreateLobby(_ context.Context, l store.Doc) error {
	if _, exists := m.lobbies[l.ID]; exists {
		return store.ErrConflict
	}
	m.lobbies[l.ID] = l
	return nil
}
func (m *memStore) PutLobby(_ context.Context, l store.Doc) error {
	m.lobbies[l.ID] = l
	return nil
}
func (m *memStore) GetLobby(_ context.Context, id string) (store.Doc, error) {
	d, ok := m.lobbies[id]
	if !ok {
		return d, store.ErrNotFound
	}
	return d, nil
}
func (m *memStore) LobbyByCode(_ context.Context, code string) (store.Doc, error) {
	for _, d := range m.lobbies {
		if d.Code == code {
			return d, nil
		}
	}
	return store.Doc{}, store.ErrNotFound
}
func (m *memStore) PublicLobbies(context.Context, int64, int) ([]store.Doc, error) {
	var out []store.Doc
	for _, d := range m.lobbies {
		if !d.Private {
			out = append(out, d)
		}
	}
	return out, nil
}
func (m *memStore) HostedLobbies(_ context.Context, player string, _ int64) ([]string, error) {
	out := []string{}
	for _, d := range m.lobbies {
		if d.Owner == player {
			out = append(out, d.ID)
		}
	}
	return out, nil
}
func (m *memStore) JoinedLobbies(_ context.Context, player string, _ int64) ([]string, error) {
	out := []string{}
	for _, d := range m.lobbies {
		var doc map[string]any
		if json.Unmarshal(d.Body, &doc) == nil {
			for _, x := range doc["players"].([]any) {
				if x.(map[string]any)["id"] == player {
					out = append(out, d.ID)
					break
				}
			}
		}
	}
	return out, nil
}
func (m *memStore) DeleteLobby(_ context.Context, id string) error {
	delete(m.lobbies, id)
	return nil
}
func (m *memStore) Touch(_ context.Context, id string) error {
	if _, ok := m.lobbies[id]; !ok {
		return store.ErrNotFound
	}
	return nil
}
func (m *memStore) PutTicket(_ context.Context, t store.Ticket) error {
	m.tickets[t.ID] = t
	return nil
}
func (m *memStore) GetTicket(_ context.Context, id string) (store.Ticket, error) {
	t, ok := m.tickets[id]
	if !ok {
		return t, store.ErrNotFound
	}
	return t, nil
}
func (m *memStore) DeleteTicket(_ context.Context, id string) error {
	delete(m.tickets, id)
	return nil
}
func (m *memStore) Match(_ context.Context, ticket string, min, max int, _ int64) (string, error) {
	t, ok := m.tickets[ticket]
	if !ok {
		return "", store.ErrNotFound
	}
	if t.MatchID != "" {
		return t.MatchID, nil
	}
	var ids []string
	for id, x := range m.tickets {
		if x.Queue == t.Queue && x.MatchID == "" {
			ids = append(ids, id)
		}
	}
	if len(ids) < min {
		return "", nil
	}
	mid := "m" + store.ID(8)
	for _, id := range ids {
		x := m.tickets[id]
		x.MatchID = mid
		m.tickets[id] = x
	}
	return mid, nil
}
func (m *memStore) PutAllocation(_ context.Context, a store.Allocation) error {
	m.allocations[a.ID] = a
	return nil
}
func (m *memStore) AllocationByCode(_ context.Context, code string) (store.Allocation, error) {
	for _, a := range m.allocations {
		if a.JoinCode == code {
			return a, nil
		}
	}
	return store.Allocation{}, store.ErrNotFound
}
func (m *memStore) AllocationByID(_ context.Context, id string) (store.Allocation, error) {
	a, ok := m.allocations[id]
	if !ok {
		return a, store.ErrNotFound
	}
	return a, nil
}

func TestUnitySDKRoutes(t *testing.T) {
	s, err := New(context.Background(), newMemStore(), Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}

	// Auth SignInResponse must include top-level userId (AuthenticationServiceInternal.CompleteSignIn
	// passes SignInResponse.UserId to PlayerIdComponent.SetPlayerId) and JWT aud with envId:.
	code, authOut := call(t, s, HostAuth, "POST", "/v1/authentication/anonymous", "", nil)
	if code != 200 || authOut["userId"] == "" || authOut["userId"] != authOut["user"].(map[string]any)["id"] {
		t.Fatalf("POST /v1/authentication/anonymous: %d %v", code, authOut)
	}
	a, aid := authOut["idToken"].(string), authOut["userId"].(string)
	jwtParts := strings.Split(a, ".")
	rawClaims, err := base64.RawURLEncoding.DecodeString(jwtParts[1])
	if err != nil {
		t.Fatalf("decode jwt claims: %v", err)
	}
	var claims struct {
		Aud []string `json:"aud"`
	}
	if json.Unmarshal(rawClaims, &claims) != nil || len(claims.Aud) < 2 || claims.Aud[1] != "envId:production" {
		t.Fatalf("jwt aud missing envId:production: %s", string(rawClaims))
	}
	b, bid := signIn(t, s)

	// Gang Beasts v1.28.1 Unity Lobby SDK v1 direct routes:
	// POST /v1/create MUST return HTTP 201 (LobbyApiClient.CreateLobbyAsync only maps "201" -> Lobby).
	code, lob := call(t, s, HostLobby, "POST", "/v1/create", a, map[string]any{
		"name":       "gb-party",
		"maxPlayers": 4,
		"data":       map[string]any{"Crossplay": map[string]any{"value": "enabled", "visibility": "public"}},
		"player":     map[string]any{"data": map[string]any{"DisplayName": map[string]any{"value": "Host", "visibility": "member"}}},
	})
	if code != 201 || lob["hostId"] != aid || lob["upid"] == "" || lob["environmentId"] == "" {
		t.Fatalf("POST /v1/create: %d %v", code, lob)
	}
	id := lob["id"].(string)
	lcode := lob["lobbyCode"].(string)

	// POST /v1/{id}/tokens takes List<TokenRequest> and returns Dictionary<string, TokenData>.
	if code, out := call(t, s, HostLobby, "POST", "/v1/"+id+"/tokens", a, []map[string]any{{"tokenType": "wireJoin"}}); code != 200 {
		t.Fatalf("POST /v1/{id}/tokens: %d %v", code, out)
	} else {
		wj, ok := out["wireJoin"].(map[string]any)
		if !ok || wj["tokenValue"] == "" || wj["uri"] != "lobby-"+id {
			t.Fatalf("POST /v1/{id}/tokens wireJoin entry: %v", out)
		}
	}

	// POST /v1/{id} (UpdateLobbyAsync uses POST, not PUT) merges lobby data without wiping Crossplay.
	code, upd := call(t, s, HostLobby, "POST", "/v1/"+id, a, map[string]any{
		"data": map[string]any{"RelayJoinCode": map[string]any{"value": "ABC123", "visibility": "member"}},
	})
	if code != 200 {
		t.Fatalf("POST /v1/{id}: %d %v", code, upd)
	}
	ld := upd["data"].(map[string]any)
	if ld["Crossplay"] == nil || ld["RelayJoinCode"] == nil {
		t.Fatalf("POST /v1/{id} did not merge data: %v", ld)
	}

	if code, out := call(t, s, HostLobby, "POST", "/v1/joinbycode", b, map[string]any{
		"lobbyCode": strings.ToLower(lcode),
		"player":    map[string]any{"data": map[string]any{"DisplayName": map[string]any{"value": "Guest", "visibility": "member"}}},
	}); code != 200 || out["availableSlots"].(float64) != 2 {
		t.Fatalf("POST /v1/joinbycode: %d %v", code, out)
	}
	// POST /v1/{id}/players/{pid} merges player data without wiping DisplayName.
	code, pu := call(t, s, HostLobby, "POST", "/v1/"+id+"/players/"+bid, b, map[string]any{
		"allocationId": "alloc-1",
		"data":         map[string]any{"LastUpdated": map[string]any{"value": "2026-12-01T00:00:00Z", "visibility": "member"}},
	})
	if code != 200 || pu["id"] != id {
		t.Fatalf("POST /v1/{id}/players/{pid}: %d %v", code, pu)
	}
	var guestData map[string]any
	for _, x := range pu["players"].([]any) {
		pm := x.(map[string]any)
		if pm["id"] == bid {
			guestData = pm["data"].(map[string]any)
		}
	}
	if guestData["DisplayName"] == nil || guestData["LastUpdated"] == nil {
		t.Fatalf("POST /v1/{id}/players/{pid} did not merge player data: %v", guestData)
	}

	// GET /v1/joined and GET /v1/hosted return JSON arrays of lobby IDs.
	for _, ep := range []struct {
		path, tok string
		want      string
	}{
		{"/v1/joined", b, id},
		{"/v1/hosted", a, id},
	} {
		req := httptest.NewRequest("GET", ep.path, nil)
		req.Host = HostLobby
		req.Header.Set("Authorization", "Bearer "+ep.tok)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		var ids []string
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &ids) != nil || len(ids) != 1 || ids[0] != ep.want {
			t.Fatalf("GET %s: %d %s", ep.path, rec.Code, rec.Body.String())
		}
	}

	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+id+"/heartbeat", a, nil); code != 204 {
		t.Fatalf("POST /v1/{id}/heartbeat: %d", code)
	}
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+id+"/reconnect", a, nil); code != 200 {
		t.Fatalf("POST /v1/{id}/reconnect: %d", code)
	}

	// Unity Relay SDK v1 paths: POST /v1/allocate returns 201 with meta/data/UUID/64B key/reliable/secure=false.
	code, al := call(t, s, HostRelay, "POST", "/v1/allocate", a, map[string]any{"maxConnections": 8})
	if code != 201 || al["id"] == "" || al["meta"] == nil {
		t.Fatalf("POST /v1/allocate: %d %v", code, al)
	}
	allocID := al["id"].(string)
	if len(allocID) != 36 || strings.Count(allocID, "-") != 4 {
		t.Fatalf("allocationId not UUID: %q", allocID)
	}
	allocObj := al["data"].(map[string]any)["allocation"].(map[string]any)
	allocBytes, err := base64.StdEncoding.DecodeString(allocObj["allocationIdBytes"].(string))
	if err != nil || len(allocBytes) != 16 {
		t.Fatalf("allocationIdBytes invalid: %v %d", err, len(allocBytes))
	}
	hmacKey, err := base64.StdEncoding.DecodeString(allocObj["key"].(string))
	if err != nil || len(hmacKey) != 64 {
		t.Fatalf("key must be 64 bytes: %v %d", err, len(hmacKey))
	}
	ep0 := allocObj["serverEndpoints"].([]any)[0].(map[string]any)
	if _, hasRel := ep0["reliable"]; !hasRel {
		t.Fatalf("RelayServerEndpoint missing required reliable field: %v", ep0)
	}
	ep1 := allocObj["serverEndpoints"].([]any)[1].(map[string]any)
	if ep1["connectionType"] != "dtls" || ep1["secure"] != false {
		t.Fatalf("dtls endpoint must advertise secure=false for plain UDP relay: %v", ep1)
	}
	code, jc := call(t, s, HostRelay, "POST", "/v1/joincode", a, map[string]any{"allocationId": allocID})
	if code != 200 || jc["joinCode"] == "" || jc["meta"] == nil || jc["links"] == nil {
		t.Fatalf("POST /v1/joincode: %d %v", code, jc)
	}
	code, joined := call(t, s, HostRelay, "POST", "/v1/join", b, map[string]any{"joinCode": jc["joinCode"].(string)})
	if code != 200 || joined["meta"] == nil {
		t.Fatalf("POST /v1/join: %d %v", code, joined)
	}
	joinObj := joined["data"].(map[string]any)["allocation"].(map[string]any)
	if joinObj["allocationId"] == allocID || joinObj["hostConnectionData"] != allocObj["connectionData"] {
		t.Fatalf("POST /v1/join bad client allocation or hostConnectionData: %v", joinObj)
	}
	joinKey, err := base64.StdEncoding.DecodeString(joinObj["key"].(string))
	if err != nil || len(joinKey) != 64 {
		t.Fatalf("join key must be 64 bytes: %v %d", err, len(joinKey))
	}

	// Unity QoS Discovery returns data.servers[*].region and endpoints.
	for _, path := range []string{"/v1/servers", "/v1/services/relay/servers"} {
		code, out := call(t, s, HostQoS, "GET", path, a, nil)
		if code != 200 {
			t.Fatalf("GET %s%s: %d %v", HostQoS, path, code, out)
		}
		srvs := out["data"].(map[string]any)["servers"].([]any)
		if srvs[0].(map[string]any)["region"] != "openpak" {
			t.Fatalf("GET %s missing required region: %v", path, out)
		}
	}

	// Multiplay fleet QoS regions returns a top-level JSON array of MultiplayQoSRegions.
	{
		req := httptest.NewRequest("GET", "/v1/fleets/aa7c2580-5a72-11e7-9684-0242ac110009/qos-regions", nil)
		req.Host = HostMultiplay
		req.Header.Set("Authorization", "Bearer "+a)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		var regions []map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &regions) != nil || len(regions) != 1 || regions[0]["QoSRegionId"] != "openpak" {
			t.Fatalf("GET qos-regions: %d %s", rec.Code, rec.Body.String())
		}
	}

	// Unity Matchmaker SDK v2: POST returns 201, status returns top-level MultiplayAssignment, DELETE ?id= returns 200.
	code, ta := call(t, s, HostMatchmaker, "POST", "/v2/tickets", a, map[string]any{"queueName": "melee"})
	if code != 201 || ta["id"] == "" {
		t.Fatalf("POST /v2/tickets (a): %d %v", code, ta)
	}
	code, stWait := call(t, s, HostMatchmaker, "GET", "/v2/tickets/status?id="+ta["id"].(string), a, nil)
	if code != 200 || stWait["assignmentType"] != "MultiplayAssignment" || stWait["status"] != "InProgress" {
		t.Fatalf("GET /v2/tickets/status (waiting): %d %v", code, stWait)
	}
	code, tb := call(t, s, HostMatchmaker, "POST", "/v2/tickets", b, map[string]any{"queueName": "melee"})
	if code != 201 || tb["id"] == "" {
		t.Fatalf("POST /v2/tickets (b): %d %v", code, tb)
	}
	code, st := call(t, s, HostMatchmaker, "GET", "/v2/tickets/status?id="+ta["id"].(string), a, nil)
	if code != 200 || st["assignmentType"] != "MultiplayAssignment" || st["status"] != "Found" || st["ip"] != "203.0.113.9" {
		t.Fatalf("GET /v2/tickets/status (found): %d %v", code, st)
	}
	if code, _ := call(t, s, HostMatchmaker, "DELETE", "/v2/tickets?id="+ta["id"].(string), a, nil); code != 200 {
		t.Fatalf("DELETE /v2/tickets?id=: %d", code)
	}
}

func TestWireCentrifugeWebSocket(t *testing.T) {
	s, err := New(context.Background(), newMemStore(), Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	defer ts.Close()

	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(ts.URL, "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	_, _ = rw.WriteString("GET /v2/ws HTTP/1.1\r\n" +
		"Host: " + HostWire + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n")
	if err := rw.Flush(); err != nil {
		t.Fatal(err)
	}
	statusLine, err := rw.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("handshake status: %q %v", statusLine, err)
	}
	var gotAccept string
	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
		if strings.HasPrefix(line, "Sec-WebSocket-Accept:") {
			gotAccept = strings.TrimSpace(strings.TrimPrefix(line, "Sec-WebSocket-Accept:"))
		}
	}
	if gotAccept != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("unexpected Sec-WebSocket-Accept: %q", gotAccept)
	}

	sendClientText := func(msg string) {
		t.Helper()
		payload := []byte(msg)
		mask := [4]byte{0x12, 0x34, 0x56, 0x78}
		var hdr []byte
		hdr = append(hdr, 0x81)
		if len(payload) < 126 {
			hdr = append(hdr, 0x80|byte(len(payload)))
		} else {
			hdr = append(hdr, 0x80|126, byte(len(payload)>>8), byte(len(payload)))
		}
		hdr = append(hdr, mask[:]...)
		masked := make([]byte, len(payload))
		for i, b := range payload {
			masked[i] = b ^ mask[i%4]
		}
		if _, err := rw.Write(append(hdr, masked...)); err != nil {
			t.Fatal(err)
		}
		if err := rw.Flush(); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Connect command
	sendClientText(`{"id":1,"connect":{"token":"tok","subs":{"lobby-abc":{"channel":"lobby-abc","token":"ctok"}}}}`)
	op, body, err := readWSFrame(rw.Reader)
	if err != nil || op != 0x1 {
		t.Fatalf("connect reply frame: op=%d err=%v", op, err)
	}
	var rep map[string]any
	if json.Unmarshal(body, &rep) != nil || rep["id"].(float64) != 1 {
		t.Fatalf("connect reply: %s", string(body))
	}
	connRes := rep["connect"].(map[string]any)
	if connRes["subs"].(map[string]any)["lobby-abc"] == nil {
		t.Fatalf("connect subs missing lobby-abc: %s", string(body))
	}

	// 2. Subscribe command
	sendClientText(`{"id":2,"subscribe":{"channel":"lobby-xyz","token":"ctok2"}}`)
	op, body, err = readWSFrame(rw.Reader)
	if err != nil || op != 0x1 {
		t.Fatalf("subscribe reply frame: op=%d err=%v", op, err)
	}
	rep = map[string]any{}
	if json.Unmarshal(body, &rep) != nil || rep["id"].(float64) != 2 || rep["subscribe"] == nil {
		t.Fatalf("subscribe reply: %s", string(body))
	}

	// 3. Unsubscribe command
	sendClientText(`{"id":3,"unsubscribe":{"channel":"lobby-xyz"}}`)
	op, body, err = readWSFrame(rw.Reader)
	if err != nil || op != 0x1 {
		t.Fatalf("unsubscribe reply frame: op=%d err=%v", op, err)
	}
	rep = map[string]any{}
	if json.Unmarshal(body, &rep) != nil || rep["id"].(float64) != 3 {
		t.Fatalf("unsubscribe reply: %s", string(body))
	}
}

func TestCreateLobbyRejectsDuplicateID(t *testing.T) {
	s, err := New(context.Background(), newMemStore(), Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}
	hostTok, hostID := signIn(t, s)
	otherTok, _ := signIn(t, s)

	code, lob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{
		"id":         "fixed-lobby-1",
		"name":       "original",
		"maxPlayers": 4,
	})
	if code != 201 || lob["hostId"] != hostID {
		t.Fatalf("first create: %d %v", code, lob)
	}

	// Second create with the same caller-supplied id must return 409 Conflict without overwriting.
	code, _ = call(t, s, HostLobby, "POST", "/v1/create", otherTok, map[string]any{
		"id":         "fixed-lobby-1",
		"name":       "hijacked",
		"maxPlayers": 4,
	})
	if code != 409 {
		t.Fatalf("duplicate create status = %d, want 409", code)
	}

	code, got := call(t, s, HostLobby, "GET", "/v1/fixed-lobby-1", hostTok, nil)
	if code != 200 || got["hostId"] != hostID || got["name"] != "original" {
		t.Fatalf("original lobby overwritten: %d %v", code, got)
	}
}

func TestPrivateLobbyJoinByIdAndPassword(t *testing.T) {
	s, err := New(context.Background(), newMemStore(), Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}
	hostTok, _ := signIn(t, s)
	guestTok, _ := signIn(t, s)
	guest2Tok, _ := signIn(t, s)

	code, lob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{
		"name":       "secret-room",
		"maxPlayers": 4,
		"isPrivate":  true,
	})
	if code != 201 {
		t.Fatalf("create private lobby: %d %v", code, lob)
	}
	id := lob["id"].(string)
	lcode := lob["lobbyCode"].(string)
	if len(id) != 22 {
		t.Fatalf("generated lobby id length = %d (%q), want 22", len(id), id)
	}

	// Private lobbies stay hidden from query and quickjoin.
	if code, q := call(t, s, HostLobby, "POST", "/v1/query", guestTok, map[string]any{}); code != 200 || len(q["results"].([]any)) != 0 {
		t.Fatalf("private lobby leaked into query: %d %v", code, q)
	}
	if code, _ := call(t, s, HostLobby, "POST", "/v1/quickjoin", guestTok, map[string]any{}); code != 404 {
		t.Fatalf("private lobby joined via quickjoin: %d, want 404", code)
	}

	// Invited non-member joins private lobby by ID without lobbyCode (Gang Beasts Switch invite flow).
	code, joined := call(t, s, HostLobby, "POST", "/v1/"+id+"/join", guestTok, map[string]any{
		"player": map[string]any{"data": map[string]any{"DisplayName": map[string]any{"value": "Guest", "visibility": "member"}}},
	})
	if code != 200 || joined["availableSlots"].(float64) != 2 {
		t.Fatalf("join private by ID status = %d %v, want 200", code, joined)
	}
	if _, leaked := joined["lobbyCode"]; leaked {
		t.Fatalf("private lobbyCode leaked to non-host member: %v", joined)
	}

	// Joining private lobby by code still succeeds.
	if code, _ := call(t, s, HostLobby, "POST", "/v1/joinbycode", guest2Tok, map[string]any{"lobbyCode": lcode}); code != 200 {
		t.Fatalf("join private by code status = %d, want 200", code)
	}

	// Password-protected lobby enforces password and never leaks _password.
	code, pwLob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{
		"name":       "pw-room",
		"maxPlayers": 4,
		"isPrivate":  true,
		"password":   "secret99",
	})
	if code != 201 || pwLob["hasPassword"] != true {
		t.Fatalf("create password lobby: %d %v", code, pwLob)
	}
	if _, leaked := pwLob["_password"]; leaked {
		t.Fatalf("internal _password field leaked: %v", pwLob)
	}
	pwID := pwLob["id"].(string)
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+pwID+"/join", guestTok, map[string]any{}); code != 403 {
		t.Fatalf("join password lobby without password status = %d, want 403", code)
	}
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+pwID+"/join", guestTok, map[string]any{"password": "wrong"}); code != 403 {
		t.Fatalf("join password lobby with wrong password status = %d, want 403", code)
	}
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+pwID+"/join", guestTok, map[string]any{"password": "secret99"}); code != 200 {
		t.Fatalf("join password lobby with matching password status = %d, want 200", code)
	}
}

func TestWireLobbyPatchBroadcasts(t *testing.T) {
	s, err := New(context.Background(), newMemStore(), Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s)
	defer ts.Close()

	hostTok, _ := signIn(t, s)
	guestTok, guestID := signIn(t, s)
	code, lob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{
		"name":       "wire-room",
		"maxPlayers": 4,
		"isPrivate":  true,
	})
	if code != 201 {
		t.Fatalf("create: %d %v", code, lob)
	}
	id := lob["id"].(string)
	channel := "lobby-" + id

	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(ts.URL, "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	_, _ = rw.WriteString("GET /v2/ws HTTP/1.1\r\n" +
		"Host: " + HostWire + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n")
	if err := rw.Flush(); err != nil {
		t.Fatal(err)
	}
	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	sendClientText := func(msg string) {
		t.Helper()
		payload := []byte(msg)
		mask := [4]byte{0x11, 0x22, 0x33, 0x44}
		var hdr []byte
		hdr = append(hdr, 0x81)
		if len(payload) < 126 {
			hdr = append(hdr, 0x80|byte(len(payload)))
		} else {
			hdr = append(hdr, 0x80|126, byte(len(payload)>>8), byte(len(payload)))
		}
		hdr = append(hdr, mask[:]...)
		masked := make([]byte, len(payload))
		for i, b := range payload {
			masked[i] = b ^ mask[i%4]
		}
		if _, err := rw.Write(append(hdr, masked...)); err != nil {
			t.Fatal(err)
		}
		if err := rw.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	readPushPatches := func() []lobbyPatch {
		t.Helper()
		op, body, err := readWSFrame(rw.Reader)
		if err != nil || op != 0x1 {
			t.Fatalf("read push: op=%d err=%v", op, err)
		}
		var frame struct {
			Push struct {
				Channel string `json:"channel"`
				Pub     struct {
					Offset uint64 `json:"offset"`
					Data   struct {
						Payload string `json:"payload"`
					} `json:"data"`
				} `json:"pub"`
			} `json:"push"`
		}
		if err := json.Unmarshal(body, &frame); err != nil {
			t.Fatalf("unmarshal push %s: %v", string(body), err)
		}
		if frame.Push.Channel != channel || frame.Push.Pub.Offset == 0 {
			t.Fatalf("unexpected push envelope: %s", string(body))
		}
		var lp struct {
			Version int          `json:"Version"`
			Patches []lobbyPatch `json:"Patches"`
		}
		if err := json.Unmarshal([]byte(frame.Push.Pub.Data.Payload), &lp); err != nil {
			t.Fatalf("unmarshal LobbyPatches %q: %v", frame.Push.Pub.Data.Payload, err)
		}
		return lp.Patches
	}

	sendClientText(`{"id":1,"connect":{"token":"tok","subs":{"` + channel + `":{"channel":"` + channel + `","token":"ctok"}}}}`)
	if _, _, err := readWSFrame(rw.Reader); err != nil {
		t.Fatal(err)
	}

	// 1. Guest joins -> host receives /players/1 add patch.
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+id+"/join", guestTok, map[string]any{
		"player": map[string]any{"data": map[string]any{"DisplayName": map[string]any{"value": "Guest", "visibility": "member"}}},
	}); code != 200 {
		t.Fatalf("guest join: %d", code)
	}
	patches := readPushPatches()
	if len(patches) == 0 || patches[0].Op != "add" || patches[0].Path != "/players/1" {
		t.Fatalf("expected add /players/1 patch, got %+v", patches)
	}

	// 2. Host updates lobby data -> subscriber receives /data/RelayJoinCode add patch.
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+id, hostTok, map[string]any{
		"data": map[string]any{"RelayJoinCode": map[string]any{"value": "RELAY9", "visibility": "member"}},
	}); code != 200 {
		t.Fatalf("lobby update: %d", code)
	}
	patches = readPushPatches()
	foundRelay := false
	for _, p := range patches {
		if p.Op == "add" && p.Path == "/data/RelayJoinCode" {
			foundRelay = true
		}
	}
	if !foundRelay {
		t.Fatalf("expected /data/RelayJoinCode patch, got %+v", patches)
	}

	// 3. Guest updates player data -> subscriber receives /players/1/data/LastUpdated patch (and no /allocationId).
	if code, _ := call(t, s, HostLobby, "POST", "/v1/"+id+"/players/"+guestID, guestTok, map[string]any{
		"allocationId": "alloc-2",
		"data":         map[string]any{"LastUpdated": map[string]any{"value": "now", "visibility": "member"}},
	}); code != 200 {
		t.Fatalf("player update: %d", code)
	}
	patches = readPushPatches()
	foundPlayerData := false
	for _, p := range patches {
		if strings.Contains(p.Path, "allocationId") {
			t.Fatalf("unexpected unimplemented /allocationId patch: %+v", p)
		}
		if p.Op == "add" && p.Path == "/players/1/data/LastUpdated" {
			foundPlayerData = true
		}
	}
	if !foundPlayerData {
		t.Fatalf("expected /players/1/data/LastUpdated patch, got %+v", patches)
	}

	// 4. Guest leaves -> subscriber receives remove /players/1.
	if code, _ := call(t, s, HostLobby, "DELETE", "/v1/"+id+"/players/"+guestID, guestTok, nil); code != 204 {
		t.Fatalf("remove player: %d", code)
	}
	patches = readPushPatches()
	if len(patches) == 0 || patches[0].Op != "remove" || patches[0].Path != "/players/1" {
		t.Fatalf("expected remove /players/1 patch, got %+v", patches)
	}

	// 5. Host deletes lobby -> subscriber receives remove /.
	if code, _ := call(t, s, HostLobby, "DELETE", "/v1/"+id, hostTok, nil); code != 204 {
		t.Fatalf("delete lobby: %d", code)
	}
	patches = readPushPatches()
	if len(patches) != 1 || patches[0].Op != "remove" || patches[0].Path != "/" {
		t.Fatalf("expected remove / patch on delete, got %+v", patches)
	}
}

func TestPartialLobbyAndPlayerUpdatesPreserveBooleansAndFields(t *testing.T) {
	ms := newMemStore()
	s, err := New(context.Background(), ms, Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}
	hostTok, _ := signIn(t, s)
	guestTok, guestID := signIn(t, s)

	code, lob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{
		"name":       "gb-party",
		"maxPlayers": 4,
		"isPrivate":  false,
		"isLocked":   false,
		"data":       map[string]any{"Crossplay": map[string]any{"value": "enabled", "visibility": "public"}},
	})
	if code != 201 {
		t.Fatalf("create: %d %v", code, lob)
	}
	id := lob["id"].(string)

	// Unity Lobby SDK's UpdateLobbyRequest serializes unset optional fields as explicit JSON null.
	code, upd := call(t, s, HostLobby, "POST", "/v1/"+id, hostTok, map[string]any{
		"name":       nil,
		"maxPlayers": nil,
		"isPrivate":  nil,
		"isLocked":   nil,
		"password":   nil,
		"hostId":     nil,
		"data":       map[string]any{"RelayJoinCode": map[string]any{"value": "RELAY1", "visibility": "member"}},
	})
	if code != 200 {
		t.Fatalf("partial update: %d %v", code, upd)
	}
	if priv, ok := upd["isPrivate"].(bool); !ok || priv {
		t.Fatalf("update isPrivate = %#v, want bool false", upd["isPrivate"])
	}
	if locked, ok := upd["isLocked"].(bool); !ok || locked {
		t.Fatalf("update isLocked = %#v, want bool false", upd["isLocked"])
	}
	if name, ok := upd["name"].(string); !ok || name != "gb-party" {
		t.Fatalf("update name = %#v, want %q", upd["name"], "gb-party")
	}

	// Joining via /v1/lobbies/{id}/join must also return booleans (never null).
	code, joined := call(t, s, HostLobby, "POST", "/v1/lobbies/"+id+"/join", guestTok, map[string]any{
		"player": map[string]any{"allocationId": "alloc-guest", "connectionInfo": "conn-1", "data": nil},
	})
	if code != 200 {
		t.Fatalf("join: %d %v", code, joined)
	}
	if priv, ok := joined["isPrivate"].(bool); !ok || priv {
		t.Fatalf("join isPrivate = %#v, want bool false", joined["isPrivate"])
	}
	if locked, ok := joined["isLocked"].(bool); !ok || locked {
		t.Fatalf("join isLocked = %#v, want bool false", joined["isLocked"])
	}

	// Player heartbeat updates with null allocationId/connectionInfo must preserve existing values.
	code, pu := call(t, s, HostLobby, "POST", "/v1/"+id+"/players/"+guestID, guestTok, map[string]any{
		"allocationId":   nil,
		"connectionInfo": nil,
		"data":           map[string]any{"LastUpdated": map[string]any{"value": "2026-12-21T00:00:00Z", "visibility": "member"}},
	})
	if code != 200 {
		t.Fatalf("player update: %d %v", code, pu)
	}
	for _, x := range pu["players"].([]any) {
		pm := x.(map[string]any)
		if pm["id"] == guestID {
			if pm["allocationId"] != "alloc-guest" || pm["connectionInfo"] != "conn-1" {
				t.Fatalf("player update wiped fields: %v", pm)
			}
		}
	}

	// Explicit boolean updates still work and survive a subsequent null-field update.
	code, upd = call(t, s, HostLobby, "POST", "/v1/"+id, hostTok, map[string]any{"isPrivate": true, "isLocked": true})
	if code != 200 || upd["isPrivate"] != true || upd["isLocked"] != true {
		t.Fatalf("explicit bool update: %d %v", code, upd)
	}
	code, upd = call(t, s, HostLobby, "POST", "/v1/"+id, hostTok, map[string]any{"isPrivate": nil, "isLocked": nil})
	if code != 200 || upd["isPrivate"] != true || upd["isLocked"] != true {
		t.Fatalf("subsequent null update cleared booleans: %d %v", code, upd)
	}

	// Pre-existing rows stored with null isPrivate/isLocked/name are normalized on read/join.
	doc := ms.lobbies[id]
	doc.Private = false
	doc.Body = []byte(`{"id":"` + id + `","lobbyCode":"ABCDEF","name":null,"maxPlayers":4,"availableSlots":3,"isPrivate":null,"isLocked":null,"hasPassword":null,"hostId":"host","players":[{"id":"host","data":{}}],"data":null,"version":1}`)
	ms.lobbies[id] = doc

	code, norm := call(t, s, HostLobby, "POST", "/v1/lobbies/"+id+"/join", guestTok, map[string]any{})
	if code != 200 {
		t.Fatalf("join normalized lobby: %d %v", code, norm)
	}
	if _, ok := norm["isPrivate"].(bool); !ok {
		t.Fatalf("normalized isPrivate = %#v, want bool", norm["isPrivate"])
	}
	if _, ok := norm["isLocked"].(bool); !ok {
		t.Fatalf("normalized isLocked = %#v, want bool", norm["isLocked"])
	}
	if _, ok := norm["hasPassword"].(bool); !ok {
		t.Fatalf("normalized hasPassword = %#v, want bool", norm["hasPassword"])
	}
	if _, ok := norm["name"].(string); !ok {
		t.Fatalf("normalized name = %#v, want string", norm["name"])
	}
}

func TestLobbyIDLengthAndUnityErrorCodes(t *testing.T) {
	ms := newMemStore()
	s, err := New(context.Background(), ms, Config{RelayHost: "203.0.113.9", RelayPort: 9000, Region: "openpak"})
	if err != nil {
		t.Fatal(err)
	}
	hostTok, _ := signIn(t, s)
	guestTok, _ := signIn(t, s)

	isValid22 := func(id string) bool {
		if len(id) != 22 {
			return false
		}
		for i := 0; i < len(id); i++ {
			c := id[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
				return false
			}
		}
		return true
	}

	// Both /v1/create and /v1/createorjoin must mint 22-char base64url IDs fitting Switch's 22-byte invite buffer.
	code, lob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{
		"name": "gb-invite", "maxPlayers": 2, "isPrivate": true,
	})
	if code != 201 {
		t.Fatalf("create: %d %v", code, lob)
	}
	id := lob["id"].(string)
	if !isValid22(id) {
		t.Fatalf("create lobby id = %q (len %d), want 22-char base64url", id, len(id))
	}
	// Simulate Switch's fixed 22-byte INintendoInviteInterface receive buffer copy.
	var switchRecvBuf [22]byte
	n := copy(switchRecvBuf[:], id)
	receivedID := string(switchRecvBuf[:n])
	if receivedID != id {
		t.Fatalf("lobby id %q truncated to %q in 22-byte Switch invite buffer", id, receivedID)
	}
	if code, joined := call(t, s, HostLobby, "POST", "/v1/"+receivedID+"/join", guestTok, map[string]any{}); code != 200 {
		t.Fatalf("join via 22-byte Switch invite buffer: %d %v", code, joined)
	}

	code, coj := call(t, s, HostLobby, "POST", "/v1/createorjoin", hostTok, map[string]any{"name": "coj", "maxPlayers": 2})
	if code != 200 {
		t.Fatalf("createorjoin: %d %v", code, coj)
	}
	if cojID := coj["id"].(string); !isValid22(cojID) {
		t.Fatalf("createorjoin lobby id = %q (len %d), want 22-char base64url", cojID, len(cojID))
	}

	// Error replies must carry Unity Lobby numeric "code" values (never omitted/0).
	checkErrCode := func(label string, gotHTTP, wantHTTP int, body map[string]any, wantUnity int) {
		t.Helper()
		if gotHTTP != wantHTTP {
			t.Fatalf("%s: http %d, want %d (%v)", label, gotHTTP, wantHTTP, body)
		}
		if got, _ := body["code"].(float64); int(got) != wantUnity {
			t.Fatalf("%s: unity error code = %#v, want %d (%v)", label, body["code"], wantUnity, body)
		}
	}

	// 404 LobbyNotFound (16001)
	code, out := call(t, s, HostLobby, "POST", "/v1/missing-lobby-id/join", guestTok, map[string]any{})
	checkErrCode("not found", code, 404, out, lobbyErrNotFound)

	// 409 LobbyFull (16004) — id has maxPlayers=2 and host+guest are already in it
	thirdTok, _ := signIn(t, s)
	code, out = call(t, s, HostLobby, "POST", "/v1/"+id+"/join", thirdTok, map[string]any{})
	checkErrCode("full", code, 409, out, lobbyErrFull)

	// 409 LobbyLocked (16005)
	code, _ = call(t, s, HostLobby, "POST", "/v1/"+id, hostTok, map[string]any{"maxPlayers": 4, "isLocked": true})
	if code != 200 {
		t.Fatalf("lock lobby: %d", code)
	}
	code, out = call(t, s, HostLobby, "POST", "/v1/"+id+"/join", thirdTok, map[string]any{})
	checkErrCode("locked", code, 409, out, lobbyErrLocked)

	// 403 Forbidden (16403)
	code, out = call(t, s, HostLobby, "POST", "/v1/"+id, guestTok, map[string]any{"name": "nope"})
	checkErrCode("forbidden", code, 403, out, lobbyErrForbidden)

	// 409 LobbyAlreadyExists (16007)
	code, out = call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{"id": id, "maxPlayers": 4})
	checkErrCode("conflict", code, 409, out, lobbyErrAlreadyExists)

	// 403 IncorrectPassword (16009)
	code, pwLob := call(t, s, HostLobby, "POST", "/v1/create", hostTok, map[string]any{"maxPlayers": 4, "password": "secret"})
	if code != 201 {
		t.Fatalf("create pw lobby: %d", code)
	}
	code, out = call(t, s, HostLobby, "POST", "/v1/"+pwLob["id"].(string)+"/join", guestTok, map[string]any{"password": "wrong"})
	checkErrCode("wrong password", code, 403, out, lobbyErrIncorrectPassword)
}
