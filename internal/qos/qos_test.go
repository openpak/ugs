package qos

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func buildQoSRequest(title string, seq byte, id uint16, ts uint64) []byte {
	titleBytes := []byte(title)
	pkt := make([]byte, 0, 3+len(titleBytes)+11)
	pkt = append(pkt, RequestMagic, 0x00, byte(len(titleBytes)+1))
	pkt = append(pkt, titleBytes...)
	pkt = append(pkt, seq)
	pkt = binary.LittleEndian.AppendUint16(pkt, id)
	pkt = binary.LittleEndian.AppendUint64(pkt, ts)
	return pkt
}

func TestHandlePacket(t *testing.T) {
	ts := uint64(638686500000000000)
	req := buildQoSRequest("GangBeasts", 3, 0x1234, ts)
	resp, ok := HandlePacket(req)
	if !ok {
		t.Fatal("expected valid response")
	}
	if len(resp) != ResponseSize {
		t.Fatalf("len=%d, want %d", len(resp), ResponseSize)
	}
	if resp[0] != ResponseMagic {
		t.Fatalf("magic=0x%02x, want 0x%02x", resp[0], ResponseMagic)
	}
	if resp[1] != 0x00 {
		t.Fatalf("ver/flow=0x%02x, want 0x00", resp[1])
	}
	if resp[2] != 3 {
		t.Fatalf("seq=%d, want 3", resp[2])
	}
	if gotID := binary.LittleEndian.Uint16(resp[3:5]); gotID != 0x1234 {
		t.Fatalf("id=0x%04x, want 0x1234", gotID)
	}
	if gotTS := binary.LittleEndian.Uint64(resp[5:13]); gotTS != ts {
		t.Fatalf("ts=%d, want %d", gotTS, ts)
	}

	// Empty title (titleLen = 0 and titleLen = 1)
	for _, titleLen := range []byte{0, 1} {
		p := []byte{RequestMagic, 0x00, titleLen, 7, 0x34, 0x12, 1, 2, 3, 4, 5, 6, 7, 8}
		r, ok := HandlePacket(p)
		if !ok || r[0] != ResponseMagic || r[2] != 7 || binary.LittleEndian.Uint16(r[3:5]) != 0x1234 {
			t.Fatalf("empty titleLen=%d failed: ok=%v r=%x", titleLen, ok, r)
		}
	}

	// Invalid packets must be rejected
	cases := [][]byte{
		nil,
		{0x59, 0x00, 0x01},                                                   // too short
		{0x58, 0x00, 0x01, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},                  // wrong magic
		{0x59, 0x10, 0x01, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},                  // version 1
		{0x59, 0x00, 0x20, 'a', 'b', 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // truncated title
	}
	for i, c := range cases {
		if r, ok := HandlePacket(c); ok || r != nil {
			t.Fatalf("case %d: expected reject, got %x", i, r)
		}
	}
}

func TestUDPQoSLoopback(t *testing.T) {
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

	conn, err := net.Dial("udp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	// Send garbage first (should be ignored, not crash)
	if _, err := conn.Write([]byte("not-qos")); err != nil {
		t.Fatal(err)
	}

	// Send 5 probes (same burst count Unity QosJob defaults to)
	for seq := byte(0); seq < 5; seq++ {
		ts := uint64(1700000000000 + int64(seq)*100)
		req := buildQoSRequest("relay", seq, 0xCAFE, ts)
		if _, err := conn.Write(req); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("seq %d read: %v", seq, err)
		}
		if n != ResponseSize {
			t.Fatalf("seq %d len=%d, want %d", seq, n, ResponseSize)
		}
		if buf[0] != ResponseMagic || buf[1] != 0x00 || buf[2] != seq {
			t.Fatalf("seq %d bad header: %x", seq, buf[:n])
		}
		if binary.LittleEndian.Uint16(buf[3:5]) != 0xCAFE {
			t.Fatalf("seq %d bad identifier: %x", seq, buf[3:5])
		}
		if binary.LittleEndian.Uint64(buf[5:13]) != ts {
			t.Fatalf("seq %d bad timestamp: %x", seq, buf[5:13])
		}
	}
}
