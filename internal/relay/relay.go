// Package relay implements the Unity Relay binary UDP transport protocol.
//
// Wire layout (verified against Gang Beasts v1.28.1 / Unity Transport 1.x):
//
//	Standard 4-byte header on every packet:
//	  [0..1] Signature  0xDA, 0x72
//	  [2]    Version    0x00
//	  [3]    Type       uint8:
//	                      0  = Bind           (client -> server)
//	                      1  = BindReceived   (server -> client, 4 bytes)
//	                      2  = Ping           (client <-> server, 22 bytes)
//	                      3  = ConnectRequest (client -> server)
//	                      6  = Accepted       (server -> client, 36 bytes)
//	                      9  = Disconnect     (client <-> server, 36 bytes)
//	                      10 = Relay          (client <-> server, 38 + dataLen bytes)
//	                      11 = Close          (client -> server, 20 bytes)
//	                      12 = Error          (server -> client, 21 bytes)
package relay

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"
)

const (
	Signature0      byte = 0xDA
	Signature1      byte = 0x72
	ProtocolVersion byte = 0x00

	MsgBind           byte = 0
	MsgBindReceived   byte = 1
	MsgPing           byte = 2
	MsgConnectRequest byte = 3
	MsgAccepted       byte = 6
	MsgDisconnect     byte = 9
	MsgRelay          byte = 10
	MsgClose          byte = 11
	MsgError          byte = 12

	ErrInvalidProtocolVersion byte = 0
	ErrInvalidMessageType     byte = 1
	ErrInvalidMessage         byte = 2
	ErrInvalidAllocation      byte = 3
	ErrConnectionRefused      byte = 4

	HeaderSize      = 4
	AllocIDSize     = 16
	ConnDataMax     = 255
	HMACKeySize     = 64
	HMACSize        = 32
	AcceptedSize    = 36
	DisconnectSize  = 36
	RelayHeaderSize = 38
	PingMinSize     = 20
	CloseSize       = 20
	ErrorSize       = 21
	MaxPacketSize   = 2048

	DefaultBindIdleTimeout = 5 * time.Minute
	DefaultAllocTTL        = 24 * time.Hour
	DefaultSweepInterval   = 30 * time.Second
)

// AllocID is a 16-byte raw Relay allocation UUID.
type AllocID [AllocIDSize]byte

// ConnDataKey is the canonical zero-padded 255-byte ConnectionData buffer used by UTP.
type ConnDataKey [ConnDataMax]byte

// PadConnData copies b into a zero-padded 255-byte canonical ConnectionData key.
func PadConnData(b []byte) ConnDataKey {
	var k ConnDataKey
	copy(k[:], b)
	return k
}

type allocation struct {
	id             AllocID
	connData       ConnDataKey
	hmacKey        [HMACKeySize]byte
	hostID         AllocID
	isHost         bool
	maxConnections int
	createdAt      time.Time

	bound     bool
	addr      *net.UDPAddr
	lastNonce uint16
	lastSeen  time.Time
	peers     map[AllocID]struct{}
}

type outbound struct {
	addr *net.UDPAddr
	pkt  []byte
}

// Server is a stateful UDP Unity Relay transport server.
type Server struct {
	pc        net.PacketConn
	closeOnce sync.Once

	mu              sync.Mutex
	byID            map[AllocID]*allocation
	byConnData      map[ConnDataKey]*allocation
	bindIdleTimeout time.Duration
	allocTTL        time.Duration
	sweepInterval   time.Duration
	now             func() time.Time
}

// Listen binds a UDP socket on addr (e.g. ":37000" or "127.0.0.1:0").
func Listen(addr string) (*Server, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	return &Server{
		pc:              pc,
		byID:            make(map[AllocID]*allocation),
		byConnData:      make(map[ConnDataKey]*allocation),
		bindIdleTimeout: DefaultBindIdleTimeout,
		allocTTL:        DefaultAllocTTL,
		sweepInterval:   DefaultSweepInterval,
		now:             time.Now,
	}, nil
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

// RegisterHost registers a host allocation so it can Bind and accept peers.
// Calling RegisterHost again for an already-registered id is a no-op that preserves
// any live binding.
func (s *Server) RegisterHost(id [AllocIDSize]byte, connData, hmacKey []byte, maxConnections int) error {
	if len(connData) == 0 || len(connData) > ConnDataMax {
		return errors.New("relay: invalid connectionData length")
	}
	if len(hmacKey) != HMACKeySize {
		return errors.New("relay: hmacKey must be 64 bytes")
	}
	cdKey := PadConnData(connData)
	aid := AllocID(id)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[aid]; exists {
		return nil
	}
	a := &allocation{
		id:             aid,
		connData:       cdKey,
		hostID:         aid,
		isHost:         true,
		maxConnections: maxConnections,
		createdAt:      s.now(),
		peers:          make(map[AllocID]struct{}),
	}
	copy(a.hmacKey[:], hmacKey)
	s.byID[aid] = a
	s.byConnData[cdKey] = a
	return nil
}

// RegisterClient registers a joining client allocation associated with hostID.
func (s *Server) RegisterClient(id [AllocIDSize]byte, connData, hmacKey []byte, hostID [AllocIDSize]byte) error {
	if len(connData) == 0 || len(connData) > ConnDataMax {
		return errors.New("relay: invalid connectionData length")
	}
	if len(hmacKey) != HMACKeySize {
		return errors.New("relay: hmacKey must be 64 bytes")
	}
	cdKey := PadConnData(connData)
	aid := AllocID(id)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[aid]; exists {
		return nil
	}
	a := &allocation{
		id:        aid,
		connData:  cdKey,
		hostID:    AllocID(hostID),
		isHost:    false,
		createdAt: s.now(),
		peers:     make(map[AllocID]struct{}),
	}
	copy(a.hmacKey[:], hmacKey)
	s.byID[aid] = a
	s.byConnData[cdKey] = a
	return nil
}

// Serve reads UDP packets and dispatches them until ctx is canceled or Close is called.
func (s *Server) Serve(ctx context.Context) error {
	done := make(chan struct{})
	defer close(done)

	go func() {
		ticker := time.NewTicker(s.sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = s.Close()
				return
			case <-done:
				return
			case <-ticker.C:
				s.Sweep()
			}
		}
	}()

	buf := make([]byte, MaxPacketSize)
	for {
		n, rawAddr, err := s.pc.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			slog.Warn("relay read", "err", err)
			continue
		}
		src, ok := rawAddr.(*net.UDPAddr)
		if !ok {
			continue
		}
		outs := s.processPacket(buf[:n], src)
		s.sendAll(outs)
	}
}

func (s *Server) sendAll(outs []outbound) {
	for _, out := range outs {
		if out.addr == nil || len(out.pkt) == 0 {
			continue
		}
		if _, err := s.pc.WriteTo(out.pkt, out.addr); err != nil && !errors.Is(err, net.ErrClosed) {
			slog.Warn("relay write", "err", err)
		}
	}
}

// Sweep unbinds idle clients and removes expired allocations.
func (s *Server) Sweep() {
	var outs []outbound
	now := s.now()

	s.mu.Lock()
	for _, a := range s.byID {
		if a.bound && now.Sub(a.lastSeen) > s.bindIdleTimeout {
			outs = append(outs, s.unbindLocked(a)...)
		}
	}
	for id, a := range s.byID {
		if !a.bound && now.Sub(a.createdAt) > s.allocTTL {
			delete(s.byID, id)
			if cur, ok := s.byConnData[a.connData]; ok && cur == a {
				delete(s.byConnData, a.connData)
			}
		}
	}
	s.mu.Unlock()

	s.sendAll(outs)
}

func (s *Server) unbindLocked(a *allocation) []outbound {
	var outs []outbound
	a.bound = false
	a.addr = nil
	for peerID := range a.peers {
		delete(a.peers, peerID)
		if peer, ok := s.byID[peerID]; ok {
			delete(peer.peers, a.id)
			if peer.bound && peer.addr != nil {
				outs = append(outs, outbound{
					addr: copyUDPAddr(peer.addr),
					pkt:  buildDisconnect(a.id, peer.id),
				})
			}
		}
	}
	return outs
}

func (s *Server) processPacket(pkt []byte, src *net.UDPAddr) []outbound {
	if len(pkt) < HeaderSize || pkt[0] != Signature0 || pkt[1] != Signature1 {
		return nil
	}
	if pkt[2] != ProtocolVersion {
		return nil
	}
	switch pkt[3] {
	case MsgBind:
		return s.handleBind(pkt, src)
	case MsgPing:
		return s.handlePing(pkt, src)
	case MsgConnectRequest:
		return s.handleConnectRequest(pkt, src)
	case MsgRelay:
		return s.handleRelay(pkt, src)
	case MsgDisconnect:
		return s.handleDisconnect(pkt, src)
	case MsgClose:
		return s.handleClose(pkt, src)
	default:
		return nil
	}
}

func (s *Server) handleBind(pkt []byte, src *net.UDPAddr) []outbound {
	// Header(4) + AcceptMode(1) + Nonce(2) + ConnDataLen(1) + ConnData(L) + HMAC(32)
	if len(pkt) < 8+HMACSize {
		return nil
	}
	cdLen := int(pkt[7])
	if len(pkt) != 8+cdLen+HMACSize {
		return nil
	}
	nonce := binary.LittleEndian.Uint16(pkt[5:7])
	cdKey := PadConnData(pkt[8 : 8+cdLen])
	signedPart := pkt[:8+cdLen]
	gotMAC := pkt[8+cdLen:]

	s.mu.Lock()
	defer s.mu.Unlock()

	alloc, ok := s.byConnData[cdKey]
	if !ok {
		return nil
	}
	mac := hmac.New(sha256.New, alloc.hmacKey[:])
	mac.Write(signedPart)
	if !hmac.Equal(mac.Sum(nil), gotMAC) {
		return nil
	}
	if alloc.bound && nonce < alloc.lastNonce {
		return nil
	}
	alloc.bound = true
	alloc.addr = copyUDPAddr(src)
	alloc.lastNonce = nonce
	alloc.lastSeen = s.now()

	return []outbound{{
		addr: copyUDPAddr(src),
		pkt:  []byte{Signature0, Signature1, ProtocolVersion, MsgBindReceived},
	}}
}

func (s *Server) handlePing(pkt []byte, src *net.UDPAddr) []outbound {
	if len(pkt) < PingMinSize {
		return nil
	}
	var fromID AllocID
	copy(fromID[:], pkt[4:20])

	s.mu.Lock()
	defer s.mu.Unlock()

	alloc, ok := s.byID[fromID]
	if !ok || !alloc.bound || !udpAddrEqual(alloc.addr, src) {
		return nil
	}
	alloc.lastSeen = s.now()

	reply := make([]byte, len(pkt))
	copy(reply, pkt)
	return []outbound{{
		addr: copyUDPAddr(src),
		pkt:  reply,
	}}
}

func (s *Server) handleConnectRequest(pkt []byte, src *net.UDPAddr) []outbound {
	// Header(4) + AllocationId(16) + ToConnDataLen(1) + ToConnData(L)
	if len(pkt) < 21 {
		return nil
	}
	cdLen := int(pkt[20])
	if len(pkt) != 21+cdLen {
		return nil
	}
	var fromID AllocID
	copy(fromID[:], pkt[4:20])
	targetKey := PadConnData(pkt[21 : 21+cdLen])

	s.mu.Lock()
	defer s.mu.Unlock()

	sender, ok := s.byID[fromID]
	if !ok || !sender.bound || !udpAddrEqual(sender.addr, src) {
		return nil
	}
	sender.lastSeen = s.now()

	target, ok := s.byConnData[targetKey]
	if !ok || !target.bound || target.id == sender.id {
		return nil
	}
	if _, already := target.peers[sender.id]; !already {
		if target.maxConnections > 0 && len(target.peers) >= target.maxConnections {
			return []outbound{{
				addr: copyUDPAddr(src),
				pkt:  buildError(sender.id, ErrConnectionRefused),
			}}
		}
		target.peers[sender.id] = struct{}{}
		sender.peers[target.id] = struct{}{}
	}

	return []outbound{{
		addr: copyUDPAddr(src),
		pkt:  buildAccepted(target.id, sender.id),
	}}
}

func (s *Server) handleRelay(pkt []byte, src *net.UDPAddr) []outbound {
	// Header(4) + FromAllocId(16) + ToAllocId(16) + DataLen(2 BE) + Payload(DataLen)
	if len(pkt) < RelayHeaderSize {
		return nil
	}
	dataLen := int(binary.BigEndian.Uint16(pkt[36:38]))
	if RelayHeaderSize+dataLen != len(pkt) {
		return nil
	}
	var fromID, toID AllocID
	copy(fromID[:], pkt[4:20])
	copy(toID[:], pkt[20:36])

	s.mu.Lock()
	defer s.mu.Unlock()

	sender, ok := s.byID[fromID]
	if !ok || !sender.bound || !udpAddrEqual(sender.addr, src) {
		return nil
	}
	sender.lastSeen = s.now()

	if _, linked := sender.peers[toID]; !linked {
		return nil
	}
	target, ok := s.byID[toID]
	if !ok || !target.bound || target.addr == nil {
		return nil
	}
	fwd := make([]byte, len(pkt))
	copy(fwd, pkt)
	return []outbound{{
		addr: copyUDPAddr(target.addr),
		pkt:  fwd,
	}}
}

func (s *Server) handleDisconnect(pkt []byte, src *net.UDPAddr) []outbound {
	if len(pkt) != DisconnectSize {
		return nil
	}
	var fromID, toID AllocID
	copy(fromID[:], pkt[4:20])
	copy(toID[:], pkt[20:36])

	s.mu.Lock()
	defer s.mu.Unlock()

	sender, ok := s.byID[fromID]
	if !ok || !sender.bound || !udpAddrEqual(sender.addr, src) {
		return nil
	}
	sender.lastSeen = s.now()

	if _, linked := sender.peers[toID]; !linked {
		return nil
	}
	delete(sender.peers, toID)
	target, ok := s.byID[toID]
	if !ok {
		return nil
	}
	delete(target.peers, fromID)
	if !target.bound || target.addr == nil {
		return nil
	}
	fwd := make([]byte, len(pkt))
	copy(fwd, pkt)
	return []outbound{{
		addr: copyUDPAddr(target.addr),
		pkt:  fwd,
	}}
}

func (s *Server) handleClose(pkt []byte, src *net.UDPAddr) []outbound {
	if len(pkt) != CloseSize {
		return nil
	}
	var fromID AllocID
	copy(fromID[:], pkt[4:20])

	s.mu.Lock()
	defer s.mu.Unlock()

	sender, ok := s.byID[fromID]
	if !ok || !sender.bound || !udpAddrEqual(sender.addr, src) {
		return nil
	}
	return s.unbindLocked(sender)
}

func buildAccepted(fromID, toID AllocID) []byte {
	pkt := make([]byte, AcceptedSize)
	pkt[0] = Signature0
	pkt[1] = Signature1
	pkt[2] = ProtocolVersion
	pkt[3] = MsgAccepted
	copy(pkt[4:20], fromID[:])
	copy(pkt[20:36], toID[:])
	return pkt
}

func buildDisconnect(fromID, toID AllocID) []byte {
	pkt := make([]byte, DisconnectSize)
	pkt[0] = Signature0
	pkt[1] = Signature1
	pkt[2] = ProtocolVersion
	pkt[3] = MsgDisconnect
	copy(pkt[4:20], fromID[:])
	copy(pkt[20:36], toID[:])
	return pkt
}

func buildError(allocID AllocID, code byte) []byte {
	pkt := make([]byte, ErrorSize)
	pkt[0] = Signature0
	pkt[1] = Signature1
	pkt[2] = ProtocolVersion
	pkt[3] = MsgError
	copy(pkt[4:20], allocID[:])
	pkt[20] = code
	return pkt
}

func copyUDPAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	ip := make(net.IP, len(a.IP))
	copy(ip, a.IP)
	return &net.UDPAddr{IP: ip, Port: a.Port, Zone: a.Zone}
}

func udpAddrEqual(a, b *net.UDPAddr) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Port == b.Port && a.IP.Equal(b.IP) && a.Zone == b.Zone
}
