package serve

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wire.unity3d.com serves Unity's Wire real-time subscription socket (Centrifuge v4 JSON over
// WebSocket at /v2/ws) for Lobby events, and accepts/drops non-WebSocket telemetry HTTP requests.
func (s *Server) wire() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			s.wireWS(w, r)
			return
		}
		io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodGet {
			writeJSON(w, 200, map[string]any{})
			return
		}
		w.WriteHeader(204)
	})
}

type wireCommand struct {
	ID          uint32          `json:"id"`
	Connect     *wireConnectReq `json:"connect"`
	Subscribe   *wireSubReq     `json:"subscribe"`
	Unsubscribe *wireUnsubReq   `json:"unsubscribe"`
	Ping        json.RawMessage `json:"ping"`
}

type wireConnectReq struct {
	Token string         `json:"token"`
	Subs  map[string]any `json:"subs"`
}

type wireSubReq struct {
	Channel string `json:"channel"`
	Token   string `json:"token"`
}

type wireUnsubReq struct {
	Channel string `json:"channel"`
}

type wireSub struct {
	ch chan []byte
}

type wireHub struct {
	mu      sync.Mutex
	subs    map[string]map[*wireSub]struct{}
	offsets map[string]uint64
}

func newWireHub() *wireHub {
	return &wireHub{
		subs:    map[string]map[*wireSub]struct{}{},
		offsets: map[string]uint64{},
	}
}

func (h *wireHub) subscribe(channel string, sub *wireSub) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs[channel] == nil {
		h.subs[channel] = map[*wireSub]struct{}{}
	}
	h.subs[channel][sub] = struct{}{}
	return h.offsets[channel]
}

func (h *wireHub) unsubscribe(channel string, sub *wireSub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.subs[channel]; m != nil {
		delete(m, sub)
		if len(m) == 0 {
			delete(h.subs, channel)
		}
	}
}

func (h *wireHub) publish(channel string, payload string) {
	h.mu.Lock()
	h.offsets[channel]++
	offset := h.offsets[channel]
	targets := make([]*wireSub, 0, len(h.subs[channel]))
	for sub := range h.subs[channel] {
		targets = append(targets, sub)
	}
	h.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	frame, err := json.Marshal(map[string]any{
		"push": map[string]any{
			"channel": channel,
			"pub": map[string]any{
				"data":   map[string]any{"payload": payload},
				"offset": offset,
			},
		},
	})
	if err != nil {
		return
	}
	for _, sub := range targets {
		select {
		case sub.ch <- frame:
		default:
		}
	}
}

type lobbyPatch struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

func (s *Server) publishLobbyPatches(lobbyID string, version int, patches []lobbyPatch) {
	if s.hub == nil || len(patches) == 0 {
		return
	}
	b, err := json.Marshal(map[string]any{
		"Version": version,
		"Patches": patches,
	})
	if err != nil {
		return
	}
	s.hub.publish("lobby-"+lobbyID, string(b))
}

func (s *Server) publishLobbyDeleted(lobbyID string, version int) {
	s.publishLobbyPatches(lobbyID, version, []lobbyPatch{{Op: "remove", Path: "/"}})
}

func (s *Server) wireWS(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		writeErr(w, 400, "missing Sec-WebSocket-Key")
		return
	}
	h, ok := w.(http.Hijacker)
	if !ok {
		writeErr(w, 500, "websocket hijack unsupported")
		return
	}
	conn, rw, err := h.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: " + accept + "\r\n")
	if proto := r.Header.Get("Sec-WebSocket-Protocol"); proto != "" {
		first := strings.TrimSpace(strings.Split(proto, ",")[0])
		if first != "" {
			resp.WriteString("Sec-WebSocket-Protocol: " + first + "\r\n")
		}
	}
	resp.WriteString("\r\n")
	if _, err := rw.WriteString(resp.String()); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	var wmu sync.Mutex
	sendFrame := func(opcode byte, payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeWSFrame(rw, opcode, payload)
	}
	sendJSON := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return sendFrame(0x1, b)
	}

	sub := &wireSub{ch: make(chan []byte, 64)}
	channels := map[string]bool{}
	defer func() {
		if s.hub != nil {
			for ch := range channels {
				s.hub.unsubscribe(ch, sub)
			}
		}
	}()

	done := make(chan struct{})
	defer close(done)
	go func() {
		tk := time.NewTicker(25 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case msg := <-sub.ch:
				if err := sendFrame(0x1, msg); err != nil {
					return
				}
			case <-tk.C:
				if err := sendFrame(0x1, []byte("{}")); err != nil {
					return
				}
			}
		}
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		op, payload, err := readWSFrame(rw.Reader)
		if err != nil {
			return
		}
		switch op {
		case 0x8: // close
			_ = sendFrame(0x8, nil)
			return
		case 0x9: // ping
			if err := sendFrame(0xA, payload); err != nil {
				return
			}
		case 0xA: // pong
			continue
		case 0x1, 0x2: // text or binary (Unity Wire sends UTF-8 JSON commands)
			for _, line := range strings.Split(string(payload), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				var cmd wireCommand
				if json.Unmarshal([]byte(line), &cmd) != nil {
					continue
				}
				switch {
				case cmd.Connect != nil:
					subs := map[string]any{}
					for ch := range cmd.Connect.Subs {
						var off uint64
						if s.hub != nil {
							off = s.hub.subscribe(ch, sub)
							channels[ch] = true
						}
						subs[ch] = map[string]any{"epoch": "openpak", "offset": off}
					}
					if err := sendJSON(map[string]any{
						"id": cmd.ID,
						"connect": map[string]any{
							"ping": 25,
							"pong": true,
							"subs": subs,
						},
					}); err != nil {
						return
					}
				case cmd.Subscribe != nil:
					var off uint64
					if s.hub != nil && cmd.Subscribe.Channel != "" {
						off = s.hub.subscribe(cmd.Subscribe.Channel, sub)
						channels[cmd.Subscribe.Channel] = true
					}
					if err := sendJSON(map[string]any{
						"id": cmd.ID,
						"subscribe": map[string]any{
							"epoch":  "openpak",
							"offset": off,
						},
					}); err != nil {
						return
					}
				case cmd.Unsubscribe != nil:
					if s.hub != nil && cmd.Unsubscribe.Channel != "" {
						s.hub.unsubscribe(cmd.Unsubscribe.Channel, sub)
						delete(channels, cmd.Unsubscribe.Channel)
					}
					if err := sendJSON(map[string]any{"id": cmd.ID}); err != nil {
						return
					}
				case cmd.ID != 0:
					if err := sendJSON(map[string]any{"id": cmd.ID}); err != nil {
						return
					}
				}
			}
		}
	}
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var msg []byte
	var msgOp byte
	for {
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(r, hdr); err != nil {
			return 0, nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		op := hdr[0] & 0x0f
		masked := (hdr[1] & 0x80) != 0
		n := uint64(hdr[1] & 0x7f)
		switch n {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return 0, nil, err
			}
			n = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(r, ext[:]); err != nil {
				return 0, nil, err
			}
			n = binary.BigEndian.Uint64(ext[:])
		}
		if n > 64*1024 || uint64(len(msg))+n > 64*1024 {
			return 0, nil, errors.New("ws frame too large")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(r, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range buf {
				buf[i] ^= mask[i%4]
			}
		}
		if op >= 0x8 {
			return op, buf, nil
		}
		if op != 0 {
			msgOp = op
		}
		msg = append(msg, buf...)
		if fin {
			return msgOp, msg, nil
		}
	}
}

func writeWSFrame(rw *bufio.ReadWriter, opcode byte, payload []byte) error {
	hdr := make([]byte, 0, 10)
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 65535:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 127)
		hdr = append(hdr, ext[:]...)
	}
	if _, err := rw.Write(hdr); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := rw.Write(payload); err != nil {
			return err
		}
	}
	return rw.Flush()
}
