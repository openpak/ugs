package serve

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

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
	a, aid := signIn(t, s)
	b, bid := signIn(t, s)

	// Gang Beasts v1.28.1 Unity Lobby SDK v1 direct routes (/v1/create, /v1/joinbycode, /v1/joined, /v1/{id}/tokens, etc.)
	code, lob := call(t, s, HostLobby, "POST", "/v1/create", a, map[string]any{"name": "gb-party", "maxPlayers": 4})
	if code != 200 || lob["hostId"] != aid || lob["upid"] == "" || lob["environmentId"] == "" {
		t.Fatalf("POST /v1/create: %d %v", code, lob)
	}
	id := lob["id"].(string)
	lcode := lob["lobbyCode"].(string)

	if code, out := call(t, s, HostLobby, "POST", "/v1/"+id+"/tokens", a, map[string]any{"tokenType": "wireJoin"}); code != 200 || out["tokenValue"] == "" || out["uri"] != "lobby-"+id {
		t.Fatalf("POST /v1/{id}/tokens: %d %v", code, out)
	}
	if code, out := call(t, s, HostLobby, "POST", "/v1/joinbycode", b, map[string]any{"lobbyCode": strings.ToLower(lcode)}); code != 200 || out["availableSlots"].(float64) != 2 {
		t.Fatalf("POST /v1/joinbycode: %d %v", code, out)
	}
	if code, out := call(t, s, HostLobby, "POST", "/v1/"+id+"/players/"+bid, b, map[string]any{"allocationId": "alloc-1"}); code != 200 || out["id"] != id {
		t.Fatalf("POST /v1/{id}/players/{pid}: %d %v", code, out)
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

	// Unity Relay SDK v1 paths (/v1/allocate, /v1/joincode, /v1/join)
	code, al := call(t, s, HostRelay, "POST", "/v1/allocate", a, map[string]any{"maxConnections": 8})
	if code != 200 || al["id"] == "" {
		t.Fatalf("POST /v1/allocate: %d %v", code, al)
	}
	allocID := al["id"].(string)
	code, jc := call(t, s, HostRelay, "POST", "/v1/joincode", a, map[string]any{"allocationId": allocID})
	if code != 200 || jc["joinCode"] == "" {
		t.Fatalf("POST /v1/joincode: %d %v", code, jc)
	}

	// Unity QoS Discovery & Multiplay fleet QoS paths
	for _, ep := range []struct{ host, path string }{
		{HostQoS, "/v1/servers"},
		{HostQoS, "/v1/services/relay/servers"},
		{HostMultiplay, "/v1/fleets/aa7c2580-5a72-11e7-9684-0242ac110009/qos-regions"},
	} {
		if code, out := call(t, s, ep.host, "GET", ep.path, a, nil); code != 200 {
			t.Fatalf("GET %s%s: %d %v", ep.host, ep.path, code, out)
		}
	}

	// Unity Matchmaker SDK v2 (/v2/tickets + /v2/tickets/status?id=...)
	_, ta := call(t, s, HostMatchmaker, "POST", "/v2/tickets", a, map[string]any{"queueName": "melee"})
	_, tb := call(t, s, HostMatchmaker, "POST", "/v2/tickets", b, map[string]any{"queueName": "melee"})
	code, st := call(t, s, HostMatchmaker, "GET", "/v2/tickets/status?id="+ta["id"].(string), a, nil)
	val, _ := st["value"].(map[string]any)
	if code != 200 || st["type"] != "MultiplayAssignment" || val["status"] != "Found" || val["ip"] != "203.0.113.9" {
		t.Fatalf("GET /v2/tickets/status: %d %v", code, st)
	}
	if _, ok := tb["id"].(string); !ok {
		t.Fatalf("tb missing id: %v", tb)
	}
}
