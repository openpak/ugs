// Package qos serves Unity QoS UDP latency probe requests.
//
// Wire layout (verified against Gang Beasts v1.28.1):
//
//	Request (client -> server, >= 14 bytes):
//	  [0]            Magic          uint8  (0x59)
//	  [1]            VerAndFlow     uint8  (high nibble version = 0, low nibble flow control)
//	  [2]            TitleLen       uint8  (len(title) + 1; 0 or 1 means empty title)
//	  [3..3+T-1]     Title          []byte (T = max(0, TitleLen-1) UTF-8 bytes)
//	  [3+T]          Sequence       uint8
//	  [4+T..5+T]     Identifier     uint16 (little-endian)
//	  [6+T..13+T]    Timestamp      uint64 (little-endian)
//
//	Response (server -> client, 13 bytes):
//	  [0]            Magic          uint8  (0x95)
//	  [1]            VerAndFlow     uint8  (0x00: version 0, no flow control backoff)
//	  [2]            Sequence       uint8  (echoed from request)
//	  [3..4]         Identifier     uint16 (echoed little-endian)
//	  [5..12]        Timestamp      uint64 (echoed little-endian)
package qos

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
)

const (
	RequestMagic    byte = 0x59
	ResponseMagic   byte = 0x95
	ProtocolVersion byte = 0
	MinRequestSize       = 14
	ResponseSize         = 13
	MaxPacketSize        = 1500
)

// HandlePacket parses a Unity QoS UDP request datagram and returns the 13-byte
// QoS response. Returns (nil, false) for malformed or non-QoS datagrams.
func HandlePacket(req []byte) ([]byte, bool) {
	if len(req) < MinRequestSize {
		return nil, false
	}
	if req[0] != RequestMagic {
		return nil, false
	}
	if (req[1] >> 4) != ProtocolVersion {
		return nil, false
	}
	titleBytes := 0
	if req[2] > 0 {
		titleBytes = int(req[2]) - 1
	}
	tailOff := 3 + titleBytes
	if len(req) < tailOff+11 {
		return nil, false
	}
	resp := make([]byte, ResponseSize)
	resp[0] = ResponseMagic
	resp[1] = 0x00
	copy(resp[2:13], req[tailOff:tailOff+11])
	return resp, true
}

// Server responds to Unity QoS UDP probe packets.
type Server struct {
	pc        net.PacketConn
	closeOnce sync.Once
}

// Listen binds a UDP socket on addr (e.g. ":37001" or "127.0.0.1:0").
func Listen(addr string) (*Server, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{pc: pc}, nil
}

// Addr returns the local UDP address the server is bound to.
func (s *Server) Addr() net.Addr { return s.pc.LocalAddr() }

// Close closes the underlying UDP socket.
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.pc.Close()
	})
	return err
}

// Serve reads UDP QoS probes and sends replies until ctx is canceled or Close is called.
func (s *Server) Serve(ctx context.Context) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-done:
		}
	}()

	buf := make([]byte, MaxPacketSize)
	for {
		n, addr, err := s.pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			slog.Warn("qos read", "err", err)
			continue
		}
		resp, ok := HandlePacket(buf[:n])
		if !ok {
			continue
		}
		if _, err := s.pc.WriteTo(resp, addr); err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Warn("qos write", "err", err)
		}
	}
}
