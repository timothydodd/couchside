package discovery

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
)

// JellyfinPort is where Jellyfin apps broadcast their search for servers.
const JellyfinPort = 7359

// RunJellyfin answers Jellyfin apps' search ("Who is JellyfinServer?",
// broadcast over UDP), until ctx ends, with the same limits as Run. It uses
// the Responder's ID, Name, Port and URL; addr is for tests ("" listens on
// JellyfinPort).
func (d *Responder) RunJellyfin(ctx context.Context, addr string) error {
	if addr == "" {
		addr = ":" + strconv.Itoa(JellyfinPort)
	}
	laddr, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", laddr)
	if err != nil {
		return err
	}
	return d.serveJellyfin(ctx, conn)
}

func (d *Responder) serveJellyfin(ctx context.Context, conn *net.UDPConn) error {
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	slog.Info("lan discovery: answering Jellyfin apps", "addr", conn.LocalAddr().String())
	buf := make([]byte, 512)
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Debug("lan discovery: read", "err", err)
			continue
		}
		if !strings.Contains(strings.ToLower(string(buf[:n])), "who is jellyfinserver") || !d.admit(src.IP.String(), time.Now()) {
			continue
		}
		if b := d.jellyfinAnswer(src); b != nil {
			_, _ = conn.WriteToUDP(b, src)
		}
		d.done()
	}
}

func (d *Responder) jellyfinAnswer(to *net.UDPAddr) []byte {
	base := strings.TrimRight(d.URL, "/")
	if base == "" {
		// The address the asker can reach us on is the one a packet to it leaves from.
		c, err := net.DialUDP("udp4", nil, to)
		if err != nil {
			return nil
		}
		base = "http://" + net.JoinHostPort(c.LocalAddr().(*net.UDPAddr).IP.String(), strconv.Itoa(d.Port))
		c.Close()
	}
	b, err := json.Marshal(map[string]any{"Address": base, "Id": strings.ReplaceAll(d.ID, "-", ""), "Name": d.Name, "EndpointAddress": nil})
	if err != nil {
		return nil
	}
	return b
}
