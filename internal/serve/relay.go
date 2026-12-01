package serve

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"openpak/ugs/internal/store"
)

const (
	relayConnDataLen = 16
	relayHMACKeyLen  = 64
)

func rnd(n int) []byte { b := make([]byte, n); _, _ = rand.Read(b); return b }

func newUUID4() (string, [16]byte) {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16]), raw
}

// ParseUUID16 parses a canonical 36-char UUID string (or 32 hex chars) into 16 raw bytes.
func ParseUUID16(h string) ([16]byte, bool) {
	var out [16]byte
	h = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(h), "-", ""))
	if len(h) != 32 {
		return out, false
	}
	for i := 0; i < 16; i++ {
		var v byte
		for _, c := range []byte(h[2*i : 2*i+2]) {
			v <<= 4
			switch {
			case c >= '0' && c <= '9':
				v |= c - '0'
			case c >= 'a' && c <= 'f':
				v |= c - 'a' + 10
			default:
				return out, false
			}
		}
		out[i] = v
	}
	return out, true
}

func joinCode() string {
	const a = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := rnd(6)
	for i := range b {
		b[i] = a[int(b[i])%len(a)]
	}
	return string(b)
}

// endpoints advertises both "udp" and "dtls" connection types on the UDP relay port with
// secure: false. Unity's RelayServerData copies endpoint.Secure into IsSecure, so clients that
// request connectionType "dtls" (such as Gang Beasts) speak plain UDP with HMAC-SHA256 Bind auth.
func (s *Server) endpoints() []any {
	var out []any
	for _, t := range []string{"udp", "dtls"} {
		out = append(out, map[string]any{
			"connectionType": t,
			"host":           s.cfg.RelayHost,
			"port":           s.cfg.RelayPort,
			"network":        "udp",
			"reliable":       false,
			"secure":         false,
		})
	}
	return out
}

func (s *Server) hostAllocationBody(a store.Allocation, idBytes [16]byte) map[string]any {
	return map[string]any{
		"allocationId":      a.ID,
		"allocationIdBytes": b64(idBytes[:]),
		"region":            a.Region,
		"serverEndpoints":   s.endpoints(),
		"relayServer":       map[string]any{"ipV4": s.cfg.RelayHost, "port": s.cfg.RelayPort},
		"key":               b64(a.HMACKey),
		"connectionData":    b64(a.ConnectionData),
		"maxConnections":    a.MaxConnections,
	}
}

func (s *Server) joinAllocationBody(clientID string, clientIDBytes [16]byte, region string, clientKey, clientConnData, hostConnData []byte, maxConnections int) map[string]any {
	return map[string]any{
		"allocationId":       clientID,
		"allocationIdBytes":  b64(clientIDBytes[:]),
		"region":             region,
		"serverEndpoints":    s.endpoints(),
		"relayServer":        map[string]any{"ipV4": s.cfg.RelayHost, "port": s.cfg.RelayPort},
		"key":                b64(clientKey),
		"connectionData":     b64(clientConnData),
		"hostConnectionData": b64(hostConnData),
		"maxConnections":     maxConnections,
	}
}

// reply answers with Unity Relay/QoS required envelope fields (meta, links, data) plus top-level
// mirrors so a client reading either envelope finds them.
func reply(w http.ResponseWriter, code int, m map[string]any) {
	out := map[string]any{
		"meta":  map[string]any{"requestId": store.ID(8), "status": code},
		"links": map[string]any{},
		"data":  m,
	}
	for k, v := range m {
		out[k] = v
	}
	writeJSON(w, code, out)
}

func (s *Server) noRelay(w http.ResponseWriter) bool {
	if s.cfg.RelayHost == "" {
		writeErr(w, 503, "relay not available")
		return true
	}
	return false
}

// relay serves allocations, join codes, joins, and regions. Allocations are persisted in
// Postgres and registered with the live UDP Relay transport when configured.
func (s *Server) relay() http.Handler {
	mux := http.NewServeMux()
	allocate := func(statusCode int) http.HandlerFunc {
		return s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
			if s.noRelay(w) {
				return
			}
			in := readJSON(r)
			id := str(in, "allocationId")
			idBytes, ok := ParseUUID16(id)
			if !ok {
				id, idBytes = newUUID4()
			}
			a := store.Allocation{
				ID:             id,
				Player:         p,
				JoinCode:       joinCode(),
				Region:         s.cfg.Region,
				MaxConnections: num(in, "maxConnections", 8),
				ConnectionData: rnd(relayConnDataLen),
				HMACKey:        rnd(relayHMACKeyLen),
			}
			if err := s.db.PutAllocation(r.Context(), a); err != nil {
				writeErr(w, 500, "internal error")
				return
			}
			if s.cfg.Relay != nil {
				if err := s.cfg.Relay.RegisterHost(idBytes, a.ConnectionData, a.HMACKey, a.MaxConnections); err != nil {
					writeErr(w, 500, "internal error")
					return
				}
			}
			reply(w, statusCode, map[string]any{"id": a.ID, "allocation": s.hostAllocationBody(a, idBytes)})
		})
	}
	joinCodeH := s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		a, err := s.db.AllocationByID(r.Context(), str(readJSON(r), "allocationId"))
		if err != nil || a.Player != p {
			writeErr(w, 404, "allocation not found")
			return
		}
		reply(w, 200, map[string]any{"joinCode": a.JoinCode})
	})
	mux.HandleFunc("POST /v1/allocate", allocate(201))
	mux.HandleFunc("POST /v1/allocations", allocate(201))
	mux.HandleFunc("POST /v1/joincode", joinCodeH)
	mux.HandleFunc("POST /v1/join-codes", joinCodeH)
	mux.HandleFunc("POST /v1/join", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		if s.noRelay(w) {
			return
		}
		a, err := s.db.AllocationByCode(r.Context(), strings.ToUpper(str(readJSON(r), "joinCode")))
		if err != nil || len(a.ConnectionData) == 0 || len(a.HMACKey) != relayHMACKeyLen {
			writeErr(w, 404, "join code not found")
			return
		}
		hostIDBytes, ok := ParseUUID16(a.ID)
		if !ok {
			writeErr(w, 500, "internal error")
			return
		}
		clientID, clientIDBytes := newUUID4()
		clientConnData := rnd(relayConnDataLen)
		clientKey := rnd(relayHMACKeyLen)
		if s.cfg.Relay != nil {
			// Ensure host allocation is registered (idempotent across service restarts).
			if err := s.cfg.Relay.RegisterHost(hostIDBytes, a.ConnectionData, a.HMACKey, a.MaxConnections); err != nil {
				writeErr(w, 500, "internal error")
				return
			}
			if err := s.cfg.Relay.RegisterClient(clientIDBytes, clientConnData, clientKey, hostIDBytes); err != nil {
				writeErr(w, 500, "internal error")
				return
			}
		}
		reply(w, 200, map[string]any{
			"allocation": s.joinAllocationBody(clientID, clientIDBytes, a.Region, clientKey, clientConnData, a.ConnectionData, a.MaxConnections),
		})
	}))
	mux.HandleFunc("GET /v1/regions", s.authed(func(w http.ResponseWriter, r *http.Request, p string) {
		reply(w, 200, map[string]any{"regions": []any{map[string]any{"id": s.cfg.Region, "description": "OpenPak"}}})
	}))
	return notFound(mux)
}

// qos lists the QoS probe server for latency measurement (answered by internal/qos over UDP).
func (s *Server) qos() http.Handler {
	mux := http.NewServeMux()
	servers := func(w http.ResponseWriter, r *http.Request) {
		if s.noRelay(w) {
			return
		}
		port := s.cfg.QoSPort
		if port == 0 {
			port = s.cfg.RelayPort
		}
		srv := []any{map[string]any{
			"region":    s.cfg.Region,
			"regionId":  s.cfg.Region,
			"services":  []string{"relay", "multiplay"},
			"ipv4":      s.cfg.RelayHost,
			"ipv6":      nil,
			"port":      port,
			"endpoints": []any{s.cfg.RelayHost + ":" + strings.TrimSpace(strconv.Itoa(port))},
		}}
		reply(w, 200, map[string]any{"servers": srv})
	}
	mux.HandleFunc("GET /v1/servers", servers)
	mux.HandleFunc("GET /v1/services/{service}/servers", servers)
	mux.HandleFunc("GET /v1/qos-servers", servers)
	return notFound(mux)
}
