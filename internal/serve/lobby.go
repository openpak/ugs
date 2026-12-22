package serve

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"openpak/ugs/internal/store"
)

// A lobby that is not heartbeaten for this long is gone (Unity's own rule is 30 s).
const lobbyTTL = 60

// Unity Lobby API error codes (ErrorStatus.code), mapped directly to LobbyExceptionReason by
// Unity's Lobby SDK. Omitting "code" (0) causes the SDK to map every error to Unknown (16999).
const (
	lobbyErrValidation        = 16000
	lobbyErrNotFound          = 16001
	lobbyErrFull              = 16004
	lobbyErrLocked            = 16005
	lobbyErrAlreadyExists     = 16007
	lobbyErrIncorrectPassword = 16009
	lobbyErrForbidden         = 16403
)

func writeLobbyErr(w http.ResponseWriter, status, unityCode int, detail string) {
	writeJSON(w, status, map[string]any{
		"title":  http.StatusText(status),
		"status": status,
		"detail": detail,
		"code":   unityCode,
	})
}

// lobbyID generates a 128-bit unpadded base64url lobby ID (22 ASCII chars, [A-Za-z0-9_-]{22}),
// matching Unity Lobby's ID format and fitting Gang Beasts Switch's fixed 22-byte friend
// invitation receive buffer without truncation.
func lobbyID() string {
	return base64.RawURLEncoding.EncodeToString(rnd(16))
}

func lobbyCode() string {
	const a = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	rand.Read(b)
	for i := range b {
		b[i] = a[int(b[i])%len(a)]
	}
	return string(b)
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// mergeData applies a Unity Lobby data patch to an existing data map:
// non-nil entries upsert keys; nil entries remove keys.
func mergeData(existing, patch map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range existing {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

func normalizeLobby(d store.Doc, m map[string]any) {
	if _, ok := m["isPrivate"].(bool); !ok {
		m["isPrivate"] = d.Private
	}
	if _, ok := m["isLocked"].(bool); !ok {
		m["isLocked"] = false
	}
	if _, ok := m["hasPassword"].(bool); !ok {
		m["hasPassword"] = false
	}
	if _, ok := m["name"].(string); !ok {
		m["name"] = ""
	}
	if _, ok := m["data"].(map[string]any); !ok {
		m["data"] = map[string]any{}
	}
}

func unmarshalLobby(d store.Doc) (map[string]any, bool) {
	m := map[string]any{}
	if json.Unmarshal(d.Body, &m) != nil {
		return nil, false
	}
	normalizeLobby(d, m)
	return m, true
}

func (s *Server) loadLobby(r *http.Request, id string) (store.Doc, map[string]any, bool) {
	d, err := s.db.GetLobby(r.Context(), id)
	if err != nil {
		return d, nil, false
	}
	m, ok := unmarshalLobby(d)
	if !ok {
		return d, nil, false
	}
	return d, m, true
}

func prepareLobbyDoc(d store.Doc, m map[string]any) store.Doc {
	normalizeLobby(d, m)
	players, _ := m["players"].([]any)
	m["availableSlots"] = int(m["maxPlayers"].(float64)) - len(players)
	m["lastUpdated"] = now()
	m["version"] = int(m["version"].(float64)) + 1
	d.Body, _ = json.Marshal(m)
	d.Private, _ = m["isPrivate"].(bool)
	return d
}

func (s *Server) saveLobby(r *http.Request, d store.Doc, m map[string]any) error {
	return s.db.PutLobby(r.Context(), prepareLobbyDoc(d, m))
}

func (s *Server) insertLobby(r *http.Request, d store.Doc, m map[string]any) error {
	return s.db.CreateLobby(r.Context(), prepareLobbyDoc(d, m))
}

func playerObj(id string, in map[string]any) map[string]any {
	p := map[string]any{"id": id, "joined": now(), "lastUpdated": now(), "data": map[string]any{}}
	if data, ok := in["data"].(map[string]any); ok {
		p["data"] = data
	}
	for _, k := range []string{"allocationId", "connectionInfo"} {
		if v, ok := in[k].(string); ok {
			p[k] = v
		}
	}
	return p
}

// view returns the client-safe lobby view: strips internal server fields and
// hides a private lobby's code from non-hosts.
func view(m map[string]any, caller string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if strings.HasPrefix(k, "_") {
			continue
		}
		out[k] = v
	}
	if out["hostId"] != caller && out["isPrivate"] == true {
		delete(out, "lobbyCode")
	}
	return out
}

func lobbyVersion(m map[string]any) int {
	switch v := m["version"].(type) {
	case int:
		return v
	case float64:
		return int(v)
	default:
		return 0
	}
}

func dataPatches(prefix string, existing, patch map[string]any) []lobbyPatch {
	var out []lobbyPatch
	for k, v := range patch {
		path := prefix + "/" + k
		if v == nil {
			if _, existed := existing[k]; existed {
				out = append(out, lobbyPatch{Op: "remove", Path: path})
			}
			continue
		}
		op := "add"
		if _, existed := existing[k]; existed {
			op = "replace"
		}
		out = append(out, lobbyPatch{Op: op, Path: path, Value: v})
	}
	return out
}

func (s *Server) lobby() http.Handler {
	direct := http.NewServeMux()
	s.lobbyDirectRoutes(direct, "/v1")
	notFound(direct)

	prefixed := http.NewServeMux()
	for _, pre := range []string{"/v1", "/lobby/v1"} {
		s.lobbyRoutes(prefixed, pre)
	}
	notFound(prefixed)

	// Unity's Lobby SDK v1 (as shipped in Gang Beasts v1.28.1) calls base URL
	// https://lobby.services.api.unity.com/v1 directly (/v1/create, /v1/joinbycode,
	// /v1/joined, /v1/query, /v1/{id}, ...). Dispatch /v1/lobbies* and /lobby/v1/*
	// to the prefixed mux so wildcard segments never collide.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/v1/lobbies" || strings.HasPrefix(p, "/v1/lobbies/") || strings.HasPrefix(p, "/lobby/v1/") {
			prefixed.ServeHTTP(w, r)
			return
		}
		direct.ServeHTTP(w, r)
	})
}

func (s *Server) createLobby(w http.ResponseWriter, r *http.Request, p string, statusCode int) {
	in := readJSON(r)
	max := num(in, "maxPlayers", 0)
	if max < 1 || max > 100 {
		writeLobbyErr(w, 422, lobbyErrValidation, "maxPlayers must be 1 to 100")
		return
	}
	priv, _ := in["isPrivate"].(bool)
	locked, _ := in["isLocked"].(bool)
	pl, _ := in["player"].(map[string]any)
	id := str(in, "id")
	if id == "" {
		id = lobbyID()
	}
	code := lobbyCode()
	pw := str(in, "password")
	upid := r.Header.Get("ProjectId")
	if upid == "" {
		upid = "openpak"
	}
	envID := r.Header.Get("Unity-Environment-Id")
	if envID == "" {
		envID = "production"
	}
	m := map[string]any{
		"id": id, "upid": upid, "environmentId": envID, "lobbyCode": code,
		"name": str(in, "name"), "maxPlayers": float64(max), "isPrivate": priv, "isLocked": locked,
		"hasPassword": pw != "", "hostId": p, "players": []any{playerObj(p, pl)}, "data": in["data"],
		"created": now(), "version": float64(0),
	}
	if pw != "" {
		m["_password"] = pw
	}
	if m["data"] == nil {
		m["data"] = map[string]any{}
	}
	if err := s.insertLobby(r, store.Doc{ID: id, Code: code, Owner: p}, m); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeLobbyErr(w, http.StatusConflict, lobbyErrAlreadyExists, "lobby already exists")
			return
		}
		writeErr(w, 500, "internal error")
		return
	}
	writeJSON(w, statusCode, view(m, p))
}

func (s *Server) joinLobby(w http.ResponseWriter, r *http.Request, p string, d store.Doc, m, in map[string]any) {
	if in == nil {
		in = readJSON(r)
	}
	players, _ := m["players"].([]any)
	for _, x := range players {
		if x.(map[string]any)["id"] == p {
			writeJSON(w, 200, view(m, p))
			return
		}
	}
	// Unity Lobby's isPrivate flag hides a lobby from Query/QuickJoin while still
	// permitting JoinLobbyById (used by platform invitations, which carry lobbyId
	// and never send lobbyCode) and JoinLobbyByCode. Only password-protected
	// lobbies require a matching password on join.
	if pw, _ := m["_password"].(string); pw != "" {
		got := str(in, "password")
		if len(got) != len(pw) || subtle.ConstantTimeCompare([]byte(got), []byte(pw)) != 1 {
			writeLobbyErr(w, http.StatusForbidden, lobbyErrIncorrectPassword, "invalid lobby password")
			return
		}
	}
	if locked, _ := m["isLocked"].(bool); locked {
		writeLobbyErr(w, 409, lobbyErrLocked, "lobby is locked")
		return
	}
	if len(players) >= int(m["maxPlayers"].(float64)) {
		writeLobbyErr(w, 409, lobbyErrFull, "lobby is full")
		return
	}
	pl, _ := in["player"].(map[string]any)
	newPlayer := playerObj(p, pl)
	idx := len(players)
	m["players"] = append(players, newPlayer)
	if s.saveLobby(r, d, m) != nil {
		writeErr(w, 500, "internal error")
		return
	}
	s.publishLobbyPatches(d.ID, lobbyVersion(m), []lobbyPatch{
		{Op: "add", Path: fmt.Sprintf("/players/%d", idx), Value: newPlayer},
		{Op: "replace", Path: "/availableSlots", Value: m["availableSlots"]},
		{Op: "replace", Path: "/lastUpdated", Value: m["lastUpdated"]},
	})
	writeJSON(w, 200, view(m, p))
}

func (s *Server) updateLobby(w http.ResponseWriter, r *http.Request, p string) {
	d, m, ok := s.loadLobby(r, r.PathValue("id"))
	if !ok {
		writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
		return
	}
	if m["hostId"] != p {
		writeLobbyErr(w, 403, lobbyErrForbidden, "only the host may update the lobby")
		return
	}
	in := readJSON(r)
	var patches []lobbyPatch
	if v, ok := in["name"].(string); ok {
		m["name"] = v
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/name", Value: v})
	}
	for _, k := range []string{"isPrivate", "isLocked"} {
		if v, ok := in[k].(bool); ok {
			m[k] = v
			patches = append(patches, lobbyPatch{Op: "replace", Path: "/" + k, Value: v})
		}
	}
	if v, ok := in["password"].(string); ok {
		if v == "" {
			delete(m, "_password")
			m["hasPassword"] = false
		} else {
			m["_password"] = v
			m["hasPassword"] = true
		}
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/hasPassword", Value: m["hasPassword"]})
	}
	if patch, ok := in["data"].(map[string]any); ok {
		cur, _ := m["data"].(map[string]any)
		patches = append(patches, dataPatches("/data", cur, patch)...)
		m["data"] = mergeData(cur, patch)
	}
	maxChanged := false
	if v := num(in, "maxPlayers", 0); v > 0 {
		m["maxPlayers"] = float64(v)
		maxChanged = true
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/maxPlayers", Value: v})
	}
	if v := str(in, "hostId"); v != "" {
		m["hostId"], d.Owner = v, v
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/hostId", Value: v})
	}
	if s.saveLobby(r, d, m) != nil {
		writeErr(w, 500, "internal error")
		return
	}
	if maxChanged {
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/availableSlots", Value: m["availableSlots"]})
	}
	if len(patches) > 0 {
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/lastUpdated", Value: m["lastUpdated"]})
		s.publishLobbyPatches(d.ID, lobbyVersion(m), patches)
	}
	writeJSON(w, 200, view(m, p))
}

func (s *Server) deleteLobby(w http.ResponseWriter, r *http.Request, p string) {
	id := r.PathValue("id")
	_, m, ok := s.loadLobby(r, id)
	if ok && m["hostId"] != p {
		writeLobbyErr(w, 403, lobbyErrForbidden, "only the host may delete the lobby")
		return
	}
	_ = s.db.DeleteLobby(r.Context(), id)
	if ok {
		s.publishLobbyDeleted(id, lobbyVersion(m)+1)
	}
	w.WriteHeader(204)
}

func (s *Server) queryLobbies(w http.ResponseWriter, r *http.Request, p string) {
	in := readJSON(r)
	count := num(in, "count", 20)
	if count < 1 || count > 100 {
		count = 20
	}
	docs, err := s.db.PublicLobbies(r.Context(), time.Now().Unix()-lobbyTTL, 200)
	if err != nil {
		writeErr(w, 500, "internal error")
		return
	}
	filters, _ := in["filter"].([]any)
	if filters == nil {
		filters, _ = in["filters"].([]any)
	}
	out := []any{}
	for _, d := range docs {
		m, ok := unmarshalLobby(d)
		if !ok || !matches(m, filters) {
			continue
		}
		delete(m, "lobbyCode")
		out = append(out, view(m, ""))
		if len(out) >= count {
			break
		}
	}
	writeJSON(w, 200, map[string]any{"results": out})
}

func (s *Server) quickJoinLobby(w http.ResponseWriter, r *http.Request, p string) {
	in := readJSON(r)
	docs, _ := s.db.PublicLobbies(r.Context(), time.Now().Unix()-lobbyTTL, 50)
	for _, d := range docs {
		m, ok := unmarshalLobby(d)
		if !ok || m["isLocked"] == true || m["availableSlots"].(float64) < 1 {
			continue
		}
		s.joinLobby(w, r, p, d, m, in)
		return
	}
	writeErr(w, 404, "no lobby to join")
}

func (s *Server) removePlayer(w http.ResponseWriter, r *http.Request, p string) {
	d, m, ok := s.loadLobby(r, r.PathValue("id"))
	if !ok {
		w.WriteHeader(204)
		return
	}
	pid := r.PathValue("pid")
	if pid != p && m["hostId"] != p {
		writeLobbyErr(w, 403, lobbyErrForbidden, "not allowed")
		return
	}
	var keep []any
	removedIdx := -1
	for i, x := range m["players"].([]any) {
		if x.(map[string]any)["id"] != pid {
			keep = append(keep, x)
		} else if removedIdx < 0 {
			removedIdx = i
		}
	}
	if len(keep) == 0 {
		_ = s.db.DeleteLobby(r.Context(), d.ID)
		s.publishLobbyDeleted(d.ID, lobbyVersion(m)+1)
	} else {
		m["players"] = keep
		hostChanged := false
		if m["hostId"] == pid { // the host left: the longest-standing player hosts
			h := keep[0].(map[string]any)["id"]
			m["hostId"], d.Owner = h, h.(string)
			hostChanged = true
		}
		if s.saveLobby(r, d, m) == nil && removedIdx >= 0 {
			patches := []lobbyPatch{
				{Op: "remove", Path: fmt.Sprintf("/players/%d", removedIdx)},
				{Op: "replace", Path: "/availableSlots", Value: m["availableSlots"]},
				{Op: "replace", Path: "/lastUpdated", Value: m["lastUpdated"]},
			}
			if hostChanged {
				patches = append(patches, lobbyPatch{Op: "replace", Path: "/hostId", Value: m["hostId"]})
			}
			s.publishLobbyPatches(d.ID, lobbyVersion(m), patches)
		}
	}
	w.WriteHeader(204)
}

func (s *Server) updatePlayer(w http.ResponseWriter, r *http.Request, p string) {
	d, m, ok := s.loadLobby(r, r.PathValue("id"))
	if !ok {
		writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
		return
	}
	pid := r.PathValue("pid")
	if pid != p {
		writeLobbyErr(w, 403, lobbyErrForbidden, "not allowed")
		return
	}
	in := readJSON(r)
	var patches []lobbyPatch
	for i, x := range m["players"].([]any) {
		if pl := x.(map[string]any); pl["id"] == pid {
			prefix := fmt.Sprintf("/players/%d", i)
			for _, k := range []string{"allocationId", "connectionInfo"} {
				if v, ok := in[k].(string); ok {
					pl[k] = v
					if k == "connectionInfo" {
						patches = append(patches, lobbyPatch{Op: "replace", Path: prefix + "/connectionInfo", Value: v})
					}
				}
			}
			if patch, ok := in["data"].(map[string]any); ok {
				cur, _ := pl["data"].(map[string]any)
				patches = append(patches, dataPatches(prefix+"/data", cur, patch)...)
				pl["data"] = mergeData(cur, patch)
			}
			ts := now()
			pl["lastUpdated"] = ts
			patches = append(patches, lobbyPatch{Op: "replace", Path: prefix + "/lastUpdated", Value: ts})
		}
	}
	if s.saveLobby(r, d, m) != nil {
		writeErr(w, 500, "internal error")
		return
	}
	if len(patches) > 0 {
		patches = append(patches, lobbyPatch{Op: "replace", Path: "/lastUpdated", Value: m["lastUpdated"]})
		s.publishLobbyPatches(d.ID, lobbyVersion(m), patches)
	}
	writeJSON(w, 200, view(m, p))
}

func (s *Server) lobbyToken(w http.ResponseWriter, r *http.Request, p string) {
	id := r.PathValue("id")
	if _, _, ok := s.loadLobby(r, id); !ok {
		writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
		return
	}
	b, _ := io.ReadAll(r.Body)
	var types []string
	var list []struct {
		TokenType string `json:"tokenType"`
	}
	if json.Unmarshal(b, &list) == nil {
		for _, item := range list {
			if item.TokenType != "" {
				types = append(types, item.TokenType)
			}
		}
	} else {
		var single struct {
			TokenType string `json:"tokenType"`
		}
		if json.Unmarshal(b, &single) == nil && single.TokenType != "" {
			types = append(types, single.TokenType)
		}
	}
	if len(types) == 0 {
		types = []string{"wireJoin"}
	}
	tok := s.mint(p)
	uri := "lobby-" + id
	out := map[string]any{}
	for _, t := range types {
		out[t] = map[string]any{"tokenValue": tok, "uri": uri}
	}
	writeJSON(w, 200, out)
}

func (s *Server) lobbyDirectRoutes(mux *http.ServeMux, pre string) {
	mux.HandleFunc("POST "+pre+"/create", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		s.createLobby(w, r, p, 201)
	}))
	mux.HandleFunc("POST "+pre+"/createorjoin", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		in := readJSON(r)
		if id := str(in, "id"); id != "" {
			if d, m, ok := s.loadLobby(r, id); ok {
				s.joinLobby(w, r, p, d, m, in)
				return
			}
		}
		max := num(in, "maxPlayers", 8)
		if max < 1 || max > 100 {
			writeLobbyErr(w, 422, lobbyErrValidation, "maxPlayers must be 1 to 100")
			return
		}
		priv, _ := in["isPrivate"].(bool)
		locked, _ := in["isLocked"].(bool)
		pl, _ := in["player"].(map[string]any)
		id := str(in, "id")
		if id == "" {
			id = lobbyID()
		}
		code := lobbyCode()
		pw := str(in, "password")
		m := map[string]any{
			"id": id, "upid": "openpak", "environmentId": "production", "lobbyCode": code,
			"name": str(in, "name"), "maxPlayers": float64(max), "isPrivate": priv, "isLocked": locked,
			"hasPassword": pw != "", "hostId": p, "players": []any{playerObj(p, pl)}, "data": in["data"],
			"created": now(), "version": float64(0),
		}
		if pw != "" {
			m["_password"] = pw
		}
		if m["data"] == nil {
			m["data"] = map[string]any{}
		}
		if err := s.insertLobby(r, store.Doc{ID: id, Code: code, Owner: p}, m); err != nil {
			if errors.Is(err, store.ErrConflict) {
				if d, existing, ok := s.loadLobby(r, id); ok {
					s.joinLobby(w, r, p, d, existing, in)
					return
				}
				writeLobbyErr(w, http.StatusConflict, lobbyErrAlreadyExists, "lobby already exists")
				return
			}
			writeErr(w, 500, "internal error")
			return
		}
		writeJSON(w, 200, view(m, p))
	}))
	mux.HandleFunc("POST "+pre+"/joinbycode", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		in := readJSON(r)
		d, err := s.db.LobbyByCode(r.Context(), strings.ToUpper(str(in, "lobbyCode")))
		if err != nil {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		m, ok := unmarshalLobby(d)
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		s.joinLobby(w, r, p, d, m, in)
	}))
	mux.HandleFunc("GET "+pre+"/joined", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		ids, err := s.db.JoinedLobbies(r.Context(), p, time.Now().Unix()-lobbyTTL)
		if err != nil {
			writeErr(w, 500, "internal error")
			return
		}
		writeJSON(w, 200, ids)
	}))
	mux.HandleFunc("GET "+pre+"/hosted", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		ids, err := s.db.HostedLobbies(r.Context(), p, time.Now().Unix()-lobbyTTL)
		if err != nil {
			writeErr(w, 500, "internal error")
			return
		}
		writeJSON(w, 200, ids)
	}))
	mux.HandleFunc("POST "+pre+"/query", s.authed(s.queryLobbies))
	mux.HandleFunc("POST "+pre+"/quickjoin", s.authed(s.quickJoinLobby))
	mux.HandleFunc("GET "+pre+"/{id}", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		_, m, ok := s.loadLobby(r, r.PathValue("id"))
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		writeJSON(w, 200, view(m, p))
	}))
	mux.HandleFunc("POST "+pre+"/{id}", s.authed(s.updateLobby))
	mux.HandleFunc("PUT "+pre+"/{id}", s.authed(s.updateLobby))
	mux.HandleFunc("DELETE "+pre+"/{id}", s.authed(s.deleteLobby))
	mux.HandleFunc("POST "+pre+"/{id}/heartbeat", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		if s.db.Touch(r.Context(), r.PathValue("id")) != nil {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		w.WriteHeader(204)
	}))
	mux.HandleFunc("POST "+pre+"/{id}/join", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		d, m, ok := s.loadLobby(r, r.PathValue("id"))
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		s.joinLobby(w, r, p, d, m, nil)
	}))
	mux.HandleFunc("POST "+pre+"/{id}/reconnect", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		_, m, ok := s.loadLobby(r, r.PathValue("id"))
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		writeJSON(w, 200, view(m, p))
	}))
	mux.HandleFunc("POST "+pre+"/{id}/tokens", s.authed(s.lobbyToken))
	mux.HandleFunc("POST "+pre+"/{id}/token", s.authed(s.lobbyToken))
	mux.HandleFunc("GET "+pre+"/{id}/token", s.authed(s.lobbyToken))
	mux.HandleFunc("POST "+pre+"/{id}/players/{pid}", s.authed(s.updatePlayer))
	mux.HandleFunc("PUT "+pre+"/{id}/players/{pid}", s.authed(s.updatePlayer))
	mux.HandleFunc("DELETE "+pre+"/{id}/players/{pid}", s.authed(s.removePlayer))
}

func (s *Server) lobbyRoutes(mux *http.ServeMux, pre string) {
	mux.HandleFunc("POST "+pre+"/lobbies", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		s.createLobby(w, r, p, 201)
	}))
	mux.HandleFunc("GET "+pre+"/lobbies/{id}", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		_, m, ok := s.loadLobby(r, r.PathValue("id"))
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		writeJSON(w, 200, view(m, p))
	}))
	mux.HandleFunc("POST "+pre+"/lobbies/{id}", s.authed(s.updateLobby))
	mux.HandleFunc("PUT "+pre+"/lobbies/{id}", s.authed(s.updateLobby))
	mux.HandleFunc("DELETE "+pre+"/lobbies/{id}", s.authed(s.deleteLobby))
	mux.HandleFunc("POST "+pre+"/lobbies/{id}/heartbeat", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		if s.db.Touch(r.Context(), r.PathValue("id")) != nil {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		w.WriteHeader(204)
	}))
	mux.HandleFunc("POST "+pre+"/lobbies/{id}/join", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		d, m, ok := s.loadLobby(r, r.PathValue("id"))
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		s.joinLobby(w, r, p, d, m, nil)
	}))
	mux.HandleFunc("POST "+pre+"/lobbies/join", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		in := readJSON(r)
		var d store.Doc
		var err error
		if id := str(in, "lobbyId"); id != "" {
			d, err = s.db.GetLobby(r.Context(), id)
		} else {
			d, err = s.db.LobbyByCode(r.Context(), strings.ToUpper(str(in, "lobbyCode")))
		}
		if err != nil {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		m, ok := unmarshalLobby(d)
		if !ok {
			writeLobbyErr(w, 404, lobbyErrNotFound, "lobby not found")
			return
		}
		s.joinLobby(w, r, p, d, m, in)
	}))
	mux.HandleFunc("POST "+pre+"/lobbies/quickjoin", s.authed(s.quickJoinLobby))
	mux.HandleFunc("POST "+pre+"/lobbies/query", s.authed(s.queryLobbies))
	mux.HandleFunc("DELETE "+pre+"/lobbies/{id}/players/{pid}", s.authed(s.removePlayer))
	mux.HandleFunc("POST "+pre+"/lobbies/{id}/players/{pid}", s.authed(s.updatePlayer))
	mux.HandleFunc("PUT "+pre+"/lobbies/{id}/players/{pid}", s.authed(s.updatePlayer))
}

// matches applies Unity's query filters to the lobby fields that can be filtered on: the
// available slots, the slot count and the indexed data entries (S1-S5, N1-N5).
func matches(m map[string]any, filters []any) bool {
	for _, f := range filters {
		fm, _ := f.(map[string]any)
		field, op, val := str(fm, "field"), str(fm, "op"), str(fm, "value")
		var have string
		switch field {
		case "AvailableSlots", "0":
			have = fmt.Sprint(m["availableSlots"])
		case "MaxPlayers":
			have = fmt.Sprint(m["maxPlayers"])
		default:
			data, _ := m["data"].(map[string]any)
			for _, e := range data {
				if em, ok := e.(map[string]any); ok && em["index"] == field {
					have = fmt.Sprint(em["value"])
				}
			}
		}
		var a, b float64
		_, ea := fmt.Sscan(have, &a)
		_, eb := fmt.Sscan(val, &b)
		numeric := ea == nil && eb == nil
		ok := true
		switch strings.ToUpper(op) {
		case "EQ", "0":
			ok = have == val
		case "NE", "1":
			ok = have != val
		case "GT", "2":
			ok = numeric && a > b
		case "GE", "3":
			ok = numeric && a >= b
		case "LT", "4":
			ok = numeric && a < b
		case "LE", "5":
			ok = numeric && a <= b
		case "CONTAINS", "6":
			ok = strings.Contains(strings.ToLower(have), strings.ToLower(val))
		}
		if !ok {
			return false
		}
	}
	return true
}
