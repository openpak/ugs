package serve

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"openpak/ugs/internal/qos"
	"openpak/ugs/internal/relay"
)

func mustB64(t *testing.T, v any) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(v.(string))
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	return b
}

func makeBindPacket(nonce uint16, connData, key []byte) []byte {
	padded := relay.PadConnData(connData)
	pkt := make([]byte, 0, 8+relay.ConnDataMax+relay.HMACSize)
	pkt = append(pkt, relay.Signature0, relay.Signature1, relay.ProtocolVersion, relay.MsgBind)
	pkt = append(pkt, 0x00)
	pkt = binary.LittleEndian.AppendUint16(pkt, nonce)
	pkt = append(pkt, byte(relay.ConnDataMax))
	pkt = append(pkt, padded[:]...)
	mac := hmac.New(sha256.New, key)
	mac.Write(pkt)
	return append(pkt, mac.Sum(nil)...)
}

func TestRelayAndQoSEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	relaySrv, err := relay.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relayErr := make(chan error, 1)
	go func() { relayErr <- relaySrv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = relaySrv.Close()
		<-relayErr
	})

	qosSrv, err := qos.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	qosErr := make(chan error, 1)
	go func() { qosErr <- qosSrv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = qosSrv.Close()
		<-qosErr
	})

	relayPort := relaySrv.Addr().(*net.UDPAddr).Port
	qosPort := qosSrv.Addr().(*net.UDPAddr).Port

	s, err := New(ctx, newMemStore(), Config{
		RelayHost: "127.0.0.1",
		RelayPort: relayPort,
		QoSPort:   qosPort,
		Region:    "openpak",
		Relay:     relaySrv,
	})
	if err != nil {
		t.Fatal(err)
	}

	hostTok, _ := signIn(t, s)
	guestTok, _ := signIn(t, s)

	// 1. QoS discovery REST -> UDP probe -> valid 13-byte response
	code, qout := call(t, s, HostQoS, "GET", "/v1/servers?region=openpak&service=relay", hostTok, nil)
	if code != 200 {
		t.Fatalf("qos discovery: %d %v", code, qout)
	}
	ep := qout["data"].(map[string]any)["servers"].([]any)[0].(map[string]any)["endpoints"].([]any)[0].(string)
	qconn, err := net.Dial("udp", ep)
	if err != nil {
		t.Fatalf("dial qos %q: %v", ep, err)
	}
	defer qconn.Close()
	_ = qconn.SetDeadline(time.Now().Add(2 * time.Second))

	title := []byte("relay")
	qreq := make([]byte, 0, 3+len(title)+11)
	qreq = append(qreq, qos.RequestMagic, 0x00, byte(len(title)+1))
	qreq = append(qreq, title...)
	qreq = append(qreq, 2) // seq
	qreq = binary.LittleEndian.AppendUint16(qreq, 0x4242)
	qreq = binary.LittleEndian.AppendUint64(qreq, 0x0102030405060708)
	if _, err := qconn.Write(qreq); err != nil {
		t.Fatal(err)
	}
	qbuf := make([]byte, 64)
	qn, err := qconn.Read(qbuf)
	if err != nil {
		t.Fatalf("qos read: %v", err)
	}
	if qn != qos.ResponseSize || qbuf[0] != qos.ResponseMagic || qbuf[1] != 0 || qbuf[2] != 2 ||
		binary.LittleEndian.Uint16(qbuf[3:5]) != 0x4242 ||
		binary.LittleEndian.Uint64(qbuf[5:13]) != 0x0102030405060708 {
		t.Fatalf("bad qos response: %x", qbuf[:qn])
	}

	// 2. Host allocates via POST /v1/allocate
	code, al := call(t, s, HostRelay, "POST", "/v1/allocate", hostTok, map[string]any{"maxConnections": 4})
	if code != 201 {
		t.Fatalf("allocate: %d %v", code, al)
	}
	hostAlloc := al["data"].(map[string]any)["allocation"].(map[string]any)
	hostAllocID := mustB64(t, hostAlloc["allocationIdBytes"])
	hostConnData := mustB64(t, hostAlloc["connectionData"])
	hostKey := mustB64(t, hostAlloc["key"])

	// 3. Host binds over UDP (first with bad HMAC -> rejected, then valid HMAC -> 4-byte BindReceived)
	hostUDP, err := net.Dial("udp", relaySrv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer hostUDP.Close()

	badBind := makeBindPacket(0, hostConnData, hostKey)
	badBind[len(badBind)-1] ^= 0x55
	_, _ = hostUDP.Write(badBind)
	_ = hostUDP.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	buf := make([]byte, 2048)
	if n, err := hostUDP.Read(buf); err == nil {
		t.Fatalf("bad HMAC bind was not rejected: got %x", buf[:n])
	}

	_, err = hostUDP.Write(makeBindPacket(0, hostConnData, hostKey))
	if err != nil {
		t.Fatal(err)
	}
	_ = hostUDP.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := hostUDP.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], []byte{0xDA, 0x72, 0x00, relay.MsgBindReceived}) {
		t.Fatalf("host BindReceived: err=%v got=%x", err, buf[:n])
	}

	// Host Ping -> echoed Ping
	ping := make([]byte, 22)
	ping[0], ping[1], ping[2], ping[3] = 0xDA, 0x72, 0x00, relay.MsgPing
	copy(ping[4:20], hostAllocID)
	binary.LittleEndian.PutUint16(ping[20:22], 1)
	if _, err := hostUDP.Write(ping); err != nil {
		t.Fatal(err)
	}
	n, err = hostUDP.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], ping) {
		t.Fatalf("host Ping: err=%v got=%x", err, buf[:n])
	}

	// 4. Host requests join code -> Guest joins via POST /v1/join
	code, jc := call(t, s, HostRelay, "POST", "/v1/joincode", hostTok, map[string]any{"allocationId": hostAlloc["allocationId"]})
	if code != 200 {
		t.Fatalf("joincode: %d %v", code, jc)
	}
	code, joined := call(t, s, HostRelay, "POST", "/v1/join", guestTok, map[string]any{"joinCode": jc["joinCode"]})
	if code != 200 {
		t.Fatalf("join: %d %v", code, joined)
	}
	guestAlloc := joined["data"].(map[string]any)["allocation"].(map[string]any)
	guestAllocID := mustB64(t, guestAlloc["allocationIdBytes"])
	guestConnData := mustB64(t, guestAlloc["connectionData"])
	guestHostConnData := mustB64(t, guestAlloc["hostConnectionData"])
	guestKey := mustB64(t, guestAlloc["key"])

	// 5. Guest binds over UDP -> BindReceived -> ConnectRequest -> 36-byte Accepted
	guestUDP, err := net.Dial("udp", relaySrv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer guestUDP.Close()
	_ = guestUDP.SetReadDeadline(time.Now().Add(2 * time.Second))

	if _, err := guestUDP.Write(makeBindPacket(0, guestConnData, guestKey)); err != nil {
		t.Fatal(err)
	}
	n, err = guestUDP.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], []byte{0xDA, 0x72, 0x00, relay.MsgBindReceived}) {
		t.Fatalf("guest BindReceived: err=%v got=%x", err, buf[:n])
	}

	paddedHostCD := relay.PadConnData(guestHostConnData)
	connReq := make([]byte, 21+relay.ConnDataMax)
	connReq[0], connReq[1], connReq[2], connReq[3] = 0xDA, 0x72, 0x00, relay.MsgConnectRequest
	copy(connReq[4:20], guestAllocID)
	connReq[20] = byte(relay.ConnDataMax)
	copy(connReq[21:], paddedHostCD[:])
	if _, err := guestUDP.Write(connReq); err != nil {
		t.Fatal(err)
	}
	n, err = guestUDP.Read(buf)
	if err != nil || n != relay.AcceptedSize || buf[3] != relay.MsgAccepted ||
		!bytes.Equal(buf[4:20], hostAllocID) || !bytes.Equal(buf[20:36], guestAllocID) {
		t.Fatalf("guest Accepted: err=%v len=%d got=%x", err, n, buf[:n])
	}

	// 6. Bidirectional Relay packets: guest -> host and host -> guest
	c2h := make([]byte, relay.RelayHeaderSize+len("utp-syn"))
	c2h[0], c2h[1], c2h[2], c2h[3] = 0xDA, 0x72, 0x00, relay.MsgRelay
	copy(c2h[4:20], guestAllocID)
	copy(c2h[20:36], hostAllocID)
	binary.BigEndian.PutUint16(c2h[36:38], uint16(len("utp-syn")))
	copy(c2h[38:], "utp-syn")
	if _, err := guestUDP.Write(c2h); err != nil {
		t.Fatal(err)
	}
	n, err = hostUDP.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], c2h) {
		t.Fatalf("relay c2h: err=%v got=%x", err, buf[:n])
	}

	h2c := make([]byte, relay.RelayHeaderSize+len("utp-ack"))
	h2c[0], h2c[1], h2c[2], h2c[3] = 0xDA, 0x72, 0x00, relay.MsgRelay
	copy(h2c[4:20], hostAllocID)
	copy(h2c[20:36], guestAllocID)
	binary.BigEndian.PutUint16(h2c[36:38], uint16(len("utp-ack")))
	copy(h2c[38:], "utp-ack")
	if _, err := hostUDP.Write(h2c); err != nil {
		t.Fatal(err)
	}
	n, err = guestUDP.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], h2c) {
		t.Fatalf("relay h2c: err=%v got=%x", err, buf[:n])
	}

	// 7. Disconnect -> forwarded to host, further relay dropped
	disc := make([]byte, relay.DisconnectSize)
	disc[0], disc[1], disc[2], disc[3] = 0xDA, 0x72, 0x00, relay.MsgDisconnect
	copy(disc[4:20], guestAllocID)
	copy(disc[20:36], hostAllocID)
	if _, err := guestUDP.Write(disc); err != nil {
		t.Fatal(err)
	}
	n, err = hostUDP.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], disc) {
		t.Fatalf("disconnect fwd: err=%v got=%x", err, buf[:n])
	}

	_, _ = guestUDP.Write(c2h)
	_ = hostUDP.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if n, err := hostUDP.Read(buf); err == nil {
		t.Fatalf("post-disconnect relay was forwarded: %x", buf[:n])
	}
}
