package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// buildUTPBind constructs a 295-byte Unity Transport 1.x Bind packet
// (255-byte zero-padded ConnectionData + 32-byte HMAC-SHA256).
func buildUTPBind(nonce uint16, connData, hmacKey []byte) []byte {
	padded := PadConnData(connData)
	pkt := make([]byte, 0, 8+ConnDataMax+HMACSize)
	pkt = append(pkt, Signature0, Signature1, ProtocolVersion, MsgBind)
	pkt = append(pkt, 0x00) // AcceptModeAuto
	pkt = binary.LittleEndian.AppendUint16(pkt, nonce)
	pkt = append(pkt, byte(ConnDataMax))
	pkt = append(pkt, padded[:]...)
	mac := hmac.New(sha256.New, hmacKey)
	mac.Write(pkt)
	return append(pkt, mac.Sum(nil)...)
}

func buildPing(allocID [AllocIDSize]byte, seq uint16) []byte {
	pkt := make([]byte, 22)
	pkt[0], pkt[1], pkt[2], pkt[3] = Signature0, Signature1, ProtocolVersion, MsgPing
	copy(pkt[4:20], allocID[:])
	binary.LittleEndian.PutUint16(pkt[20:22], seq)
	return pkt
}

func buildConnectRequest(fromID [AllocIDSize]byte, toConnData []byte) []byte {
	padded := PadConnData(toConnData)
	pkt := make([]byte, 21+ConnDataMax)
	pkt[0], pkt[1], pkt[2], pkt[3] = Signature0, Signature1, ProtocolVersion, MsgConnectRequest
	copy(pkt[4:20], fromID[:])
	pkt[20] = byte(ConnDataMax)
	copy(pkt[21:], padded[:])
	return pkt
}

func buildRelay(fromID, toID [AllocIDSize]byte, payload []byte) []byte {
	pkt := make([]byte, RelayHeaderSize+len(payload))
	pkt[0], pkt[1], pkt[2], pkt[3] = Signature0, Signature1, ProtocolVersion, MsgRelay
	copy(pkt[4:20], fromID[:])
	copy(pkt[20:36], toID[:])
	binary.BigEndian.PutUint16(pkt[36:38], uint16(len(payload)))
	copy(pkt[38:], payload)
	return pkt
}

func startTestServer(t *testing.T) *Server {
	t.Helper()
	srv, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
		<-errCh
	})
	return srv
}

func readReply(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, MaxPacketSize)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	return buf[:n]
}

func expectNoReply(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err == nil {
		t.Fatalf("expected no reply, got %d bytes: %x", n, buf[:n])
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expected timeout, got: %v", err)
	}
}

func TestRelayFullLifecycle(t *testing.T) {
	srv := startTestServer(t)

	var hostID, clientID [AllocIDSize]byte
	copy(hostID[:], randBytes(t, 16))
	copy(clientID[:], randBytes(t, 16))
	hostCD := randBytes(t, 16)
	clientCD := randBytes(t, 16)
	hostKey := randBytes(t, HMACKeySize)
	clientKey := randBytes(t, HMACKeySize)

	if err := srv.RegisterHost(hostID, hostCD, hostKey, 4); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterClient(clientID, clientCD, clientKey, hostID); err != nil {
		t.Fatal(err)
	}

	hostConn, err := net.Dial("udp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer hostConn.Close()

	clientConn, err := net.Dial("udp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()

	// 1. Bad HMAC must be silently rejected
	badBind := buildUTPBind(0, hostCD, hostKey)
	badBind[len(badBind)-1] ^= 0xFF
	if _, err := hostConn.Write(badBind); err != nil {
		t.Fatal(err)
	}
	expectNoReply(t, hostConn)

	// 2. Host Bind -> 4-byte BindReceived
	if _, err := hostConn.Write(buildUTPBind(0, hostCD, hostKey)); err != nil {
		t.Fatal(err)
	}
	rep := readReply(t, hostConn)
	if !bytes.Equal(rep, []byte{Signature0, Signature1, ProtocolVersion, MsgBindReceived}) {
		t.Fatalf("host BindReceived=%x, want da720001", rep)
	}

	// 3. Host Ping -> echoed Ping
	ping := buildPing(hostID, 1)
	if _, err := hostConn.Write(ping); err != nil {
		t.Fatal(err)
	}
	if got := readReply(t, hostConn); !bytes.Equal(got, ping) {
		t.Fatalf("host Ping reply=%x, want %x", got, ping)
	}

	// 4. Client Bind -> 4-byte BindReceived
	if _, err := clientConn.Write(buildUTPBind(0, clientCD, clientKey)); err != nil {
		t.Fatal(err)
	}
	rep = readReply(t, clientConn)
	if !bytes.Equal(rep, []byte{Signature0, Signature1, ProtocolVersion, MsgBindReceived}) {
		t.Fatalf("client BindReceived=%x, want da720001", rep)
	}

	// 5. Client ConnectRequest (using HostConnectionData) -> 36-byte Accepted(From=hostID, To=clientID)
	if _, err := clientConn.Write(buildConnectRequest(clientID, hostCD)); err != nil {
		t.Fatal(err)
	}
	acc := readReply(t, clientConn)
	if len(acc) != AcceptedSize {
		t.Fatalf("Accepted len=%d, want %d", len(acc), AcceptedSize)
	}
	if acc[0] != Signature0 || acc[1] != Signature1 || acc[2] != ProtocolVersion || acc[3] != MsgAccepted {
		t.Fatalf("Accepted header=%x", acc[:4])
	}
	if !bytes.Equal(acc[4:20], hostID[:]) {
		t.Fatalf("Accepted FromAllocationId=%x, want hostID %x", acc[4:20], hostID[:])
	}
	if !bytes.Equal(acc[20:36], clientID[:]) {
		t.Fatalf("Accepted ToAllocationId=%x, want clientID %x", acc[20:36], clientID[:])
	}
	// Host must NOT receive Accepted
	expectNoReply(t, hostConn)

	// 6. Bidirectional Relay: Client -> Host
	c2hPayload := []byte("hello-host-utp-connection-request")
	c2hPkt := buildRelay(clientID, hostID, c2hPayload)
	if _, err := clientConn.Write(c2hPkt); err != nil {
		t.Fatal(err)
	}
	gotAtHost := readReply(t, hostConn)
	if !bytes.Equal(gotAtHost, c2hPkt) {
		t.Fatalf("host received %x, want %x", gotAtHost, c2hPkt)
	}

	// 7. Bidirectional Relay: Host -> Client
	h2cPayload := []byte("hello-client-utp-connection-accept")
	h2cPkt := buildRelay(hostID, clientID, h2cPayload)
	if _, err := hostConn.Write(h2cPkt); err != nil {
		t.Fatal(err)
	}
	gotAtClient := readReply(t, clientConn)
	if !bytes.Equal(gotAtClient, h2cPkt) {
		t.Fatalf("client received %x, want %x", gotAtClient, h2cPkt)
	}

	// 8. Client Disconnect -> Host receives Disconnect, subsequent Relay packets dropped
	disc := buildDisconnect(clientID, hostID)
	if _, err := clientConn.Write(disc); err != nil {
		t.Fatal(err)
	}
	gotDisc := readReply(t, hostConn)
	if !bytes.Equal(gotDisc, disc) {
		t.Fatalf("host disconnect=%x, want %x", gotDisc, disc)
	}

	if _, err := clientConn.Write(c2hPkt); err != nil {
		t.Fatal(err)
	}
	expectNoReply(t, hostConn)
}

func TestRelayReconnectAndIdleSweep(t *testing.T) {
	srv := startTestServer(t)

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	srv.mu.Lock()
	srv.now = func() time.Time { return now }
	srv.bindIdleTimeout = 10 * time.Second
	srv.allocTTL = 60 * time.Second
	srv.mu.Unlock()

	var hostID [AllocIDSize]byte
	copy(hostID[:], randBytes(t, 16))
	hostCD := randBytes(t, 16)
	hostKey := randBytes(t, HMACKeySize)
	if err := srv.RegisterHost(hostID, hostCD, hostKey, 4); err != nil {
		t.Fatal(err)
	}

	// Initial bind with nonce 1
	c1, err := net.Dial("udp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	if _, err := c1.Write(buildUTPBind(1, hostCD, hostKey)); err != nil {
		t.Fatal(err)
	}
	_ = readReply(t, c1)

	// Replayed lower nonce (0) must be rejected
	if _, err := c1.Write(buildUTPBind(0, hostCD, hostKey)); err != nil {
		t.Fatal(err)
	}
	expectNoReply(t, c1)

	// Rebind from new UDP socket with higher nonce (2) succeeds
	c2, err := net.Dial("udp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if _, err := c2.Write(buildUTPBind(2, hostCD, hostKey)); err != nil {
		t.Fatal(err)
	}
	rep := readReply(t, c2)
	if !bytes.Equal(rep, []byte{Signature0, Signature1, ProtocolVersion, MsgBindReceived}) {
		t.Fatalf("rebind failed: %x", rep)
	}

	// Advance clock past bindIdleTimeout -> Sweep unbinds host, Ping from c2 is dropped
	srv.mu.Lock()
	now = now.Add(20 * time.Second)
	srv.mu.Unlock()
	srv.Sweep()

	if _, err := c2.Write(buildPing(hostID, 2)); err != nil {
		t.Fatal(err)
	}
	expectNoReply(t, c2)

	// Advance clock past allocTTL -> Sweep removes allocation completely, Bind is rejected
	srv.mu.Lock()
	now = now.Add(60 * time.Second)
	srv.mu.Unlock()
	srv.Sweep()

	if _, err := c2.Write(buildUTPBind(3, hostCD, hostKey)); err != nil {
		t.Fatal(err)
	}
	expectNoReply(t, c2)
}

func TestRelayMaxConnectionsSpoofAndClose(t *testing.T) {
	srv := startTestServer(t)

	var hostID, c1ID, c2ID [AllocIDSize]byte
	copy(hostID[:], randBytes(t, 16))
	copy(c1ID[:], randBytes(t, 16))
	copy(c2ID[:], randBytes(t, 16))
	hostCD, c1CD, c2CD := randBytes(t, 16), randBytes(t, 16), randBytes(t, 16)
	hostKey, c1Key, c2Key := randBytes(t, HMACKeySize), randBytes(t, HMACKeySize), randBytes(t, HMACKeySize)

	if err := srv.RegisterHost(hostID, hostCD, hostKey, 1); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterClient(c1ID, c1CD, c1Key, hostID); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterClient(c2ID, c2CD, c2Key, hostID); err != nil {
		t.Fatal(err)
	}

	hostConn, _ := net.Dial("udp", srv.Addr().String())
	c1Conn, _ := net.Dial("udp", srv.Addr().String())
	c2Conn, _ := net.Dial("udp", srv.Addr().String())
	spoofConn, _ := net.Dial("udp", srv.Addr().String())
	defer hostConn.Close()
	defer c1Conn.Close()
	defer c2Conn.Close()
	defer spoofConn.Close()

	// Bind host, c1, c2
	for _, x := range []struct {
		c   net.Conn
		cd  []byte
		key []byte
	}{
		{hostConn, hostCD, hostKey},
		{c1Conn, c1CD, c1Key},
		{c2Conn, c2CD, c2Key},
	} {
		_, _ = x.c.Write(buildUTPBind(0, x.cd, x.key))
		_ = readReply(t, x.c)
	}

	// c1 connects -> Accepted
	_, _ = c1Conn.Write(buildConnectRequest(c1ID, hostCD))
	acc := readReply(t, c1Conn)
	if len(acc) != AcceptedSize || acc[3] != MsgAccepted {
		t.Fatalf("c1 Accepted=%x", acc)
	}

	// c2 connects -> host is full (maxConnections=1) -> Error(ErrConnectionRefused)
	_, _ = c2Conn.Write(buildConnectRequest(c2ID, hostCD))
	errPkt := readReply(t, c2Conn)
	if len(errPkt) != ErrorSize || errPkt[3] != MsgError || errPkt[20] != ErrConnectionRefused {
		t.Fatalf("c2 expected ErrConnectionRefused, got %x", errPkt)
	}

	// Spoofed socket attempting to send Relay pretending to be c1 must be dropped
	_, _ = spoofConn.Write(buildRelay(c1ID, hostID, []byte("spoof")))
	expectNoReply(t, hostConn)

	// c1 sends Close -> host receives Disconnect and slot frees up so c2 can now connect
	closePkt := make([]byte, CloseSize)
	closePkt[0], closePkt[1], closePkt[2], closePkt[3] = Signature0, Signature1, ProtocolVersion, MsgClose
	copy(closePkt[4:20], c1ID[:])
	_, _ = c1Conn.Write(closePkt)
	disc := readReply(t, hostConn)
	if len(disc) != DisconnectSize || disc[3] != MsgDisconnect || !bytes.Equal(disc[4:20], c1ID[:]) {
		t.Fatalf("host expected Disconnect from c1, got %x", disc)
	}

	_, _ = c2Conn.Write(buildConnectRequest(c2ID, hostCD))
	acc2 := readReply(t, c2Conn)
	if len(acc2) != AcceptedSize || acc2[3] != MsgAccepted || !bytes.Equal(acc2[4:20], hostID[:]) {
		t.Fatalf("c2 Accepted after c1 Close=%x", acc2)
	}
}

func TestDisconnectRequiresPeerLink(t *testing.T) {
	srv := startTestServer(t)

	var hostID, peerID, outsiderHostID, outsiderID [AllocIDSize]byte
	copy(hostID[:], randBytes(t, 16))
	copy(peerID[:], randBytes(t, 16))
	copy(outsiderHostID[:], randBytes(t, 16))
	copy(outsiderID[:], randBytes(t, 16))

	hostCD, peerCD := randBytes(t, 16), randBytes(t, 16)
	outsiderHostCD, outsiderCD := randBytes(t, 16), randBytes(t, 16)
	hostKey, peerKey := randBytes(t, HMACKeySize), randBytes(t, HMACKeySize)
	outsiderHostKey, outsiderKey := randBytes(t, HMACKeySize), randBytes(t, HMACKeySize)

	if err := srv.RegisterHost(hostID, hostCD, hostKey, 4); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterClient(peerID, peerCD, peerKey, hostID); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterHost(outsiderHostID, outsiderHostCD, outsiderHostKey, 4); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterClient(outsiderID, outsiderCD, outsiderKey, outsiderHostID); err != nil {
		t.Fatal(err)
	}

	hostConn, _ := net.Dial("udp", srv.Addr().String())
	peerConn, _ := net.Dial("udp", srv.Addr().String())
	outsiderConn, _ := net.Dial("udp", srv.Addr().String())
	defer hostConn.Close()
	defer peerConn.Close()
	defer outsiderConn.Close()

	for _, x := range []struct {
		c   net.Conn
		cd  []byte
		key []byte
	}{
		{hostConn, hostCD, hostKey},
		{peerConn, peerCD, peerKey},
		{outsiderConn, outsiderCD, outsiderKey},
	} {
		_, _ = x.c.Write(buildUTPBind(0, x.cd, x.key))
		_ = readReply(t, x.c)
	}

	// Peer connects to host.
	_, _ = peerConn.Write(buildConnectRequest(peerID, hostCD))
	_ = readReply(t, peerConn)

	// Unpeered bound outsider sends Disconnect naming hostID: must be dropped, not forwarded.
	spoofDisc := make([]byte, DisconnectSize)
	spoofDisc[0], spoofDisc[1], spoofDisc[2], spoofDisc[3] = Signature0, Signature1, ProtocolVersion, MsgDisconnect
	copy(spoofDisc[4:20], outsiderID[:])
	copy(spoofDisc[20:36], hostID[:])
	_, _ = outsiderConn.Write(spoofDisc)
	expectNoReply(t, hostConn)

	// Legitimate peer link between peerID and hostID still relays traffic.
	msg := buildRelay(peerID, hostID, []byte("still-alive"))
	_, _ = peerConn.Write(msg)
	if got := readReply(t, hostConn); !bytes.Equal(got, msg) {
		t.Fatalf("relay after dropped spoof disconnect = %x, want %x", got, msg)
	}

	// Peered client sends Disconnect naming hostID: forwarded and tears down peer link.
	realDisc := make([]byte, DisconnectSize)
	realDisc[0], realDisc[1], realDisc[2], realDisc[3] = Signature0, Signature1, ProtocolVersion, MsgDisconnect
	copy(realDisc[4:20], peerID[:])
	copy(realDisc[20:36], hostID[:])
	_, _ = peerConn.Write(realDisc)
	if got := readReply(t, hostConn); !bytes.Equal(got, realDisc) {
		t.Fatalf("legitimate disconnect = %x, want %x", got, realDisc)
	}
}
