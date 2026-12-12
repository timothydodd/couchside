package discovery

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestJellyfinSearch(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &Responder{ID: "ab-cd", Name: "Den", Port: 8080}
	go func() { _ = d.serveJellyfin(ctx, conn) }()

	c, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte("hello"))
	_, _ = c.Write([]byte("Who is JellyfinServer?"))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1024)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Address, Id, Name string }
	if err := json.Unmarshal(buf[:n], &got); err != nil || got.Address != "http://127.0.0.1:8080" || got.Id != "abcd" || got.Name != "Den" {
		t.Errorf("answer = %s (%v)", buf[:n], err)
	}
}
