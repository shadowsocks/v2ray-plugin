package main

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	hyprotocol "github.com/v2fly/hysteria/core/v2/international/protocol"
	core "github.com/v2fly/v2ray-core/v5"
	vnet "github.com/v2fly/v2ray-core/v5/common/net"
	"github.com/v2fly/v2ray-core/v5/common/session"
	"github.com/v2fly/v2ray-core/v5/transport/internet"
	"github.com/v2fly/v2ray-core/v5/transport/internet/hysteria2"
	vquic "github.com/v2fly/v2ray-core/v5/transport/internet/quic"
)

const (
	udpIdleTimeout = time.Minute
	maxUDPSessions = 256
	maxUDPPayload  = 65507
	// Upstream Hysteria2 uses a 4096-byte buffer including its wire header.
	maxHyUDPPayload = 4000
)

// Each local source gets an independent tunnel and upstream UDP socket.
// Destinations advertised by the peer are never used for forwarding.
type packetTunnel interface {
	ReadPacket() ([]byte, error)
	WritePacket([]byte) error
	Close() error
}

type hyPacketTunnel struct{ conn *hysteria2.HyConn }

func (t *hyPacketTunnel) ReadPacket() ([]byte, error) {
	_, data, _, err := t.conn.ReadPacket()
	return data, err
}

func (t *hyPacketTunnel) WritePacket(data []byte) error {
	if len(data) == 0 || len(data) > maxHyUDPPayload {
		return nil // Unsupported datagrams are dropped without ending the session.
	}
	// Hysteria2 requires an address in the wire header. The receiver always
	// forwards to its configured Shadowsocks endpoint instead of this address.
	if t.conn.IsServer {
		// Use the session's synchronized send method: HyConn.WritePacket writes
		// directly to a channel that can be closed concurrently by the server.
		return t.conn.ServerUDPSession.SendChFuc(&hyprotocol.UDPMessage{
			SessionID: t.conn.ServerUDPSession.ID, FragCount: 1,
			Addr: "127.0.0.1:1", Data: append([]byte{}, data...),
		})
	}
	_, err := t.conn.WritePacket(data, vnet.UDPDestination(vnet.LocalHostIP, 1))
	return err
}

func (t *hyPacketTunnel) Close() error { return t.conn.Close() }

type udpClient struct {
	core.Server
	settings *internet.MemoryStreamConfig
	ctx      context.Context
	cancel   context.CancelFunc
	conn     net.PacketConn
	wg       sync.WaitGroup
}

func newUDPClient(server core.Server, settings *internet.MemoryStreamConfig) *udpClient {
	ctx, cancel := context.WithCancel(context.Background())
	return &udpClient{Server: server, settings: settings, ctx: ctx, cancel: cancel}
}

func (c *udpClient) Start() error {
	if err := c.Server.Start(); err != nil {
		return err
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(*localAddr, *localPort))
	if err == nil {
		c.conn, err = internet.ListenSystemPacket(c.ctx, addr, nil)
	}
	if err != nil {
		_ = c.Server.Close()
		return err
	}
	c.wg.Add(1)
	go c.serve()
	return nil
}

func (c *udpClient) Close() error {
	c.cancel()
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.wg.Wait()
	return c.Server.Close()
}

func (c *udpClient) dial(ctx context.Context) (packetTunnel, error) {
	port, err := vnet.PortFromString(*remotePort)
	if err != nil {
		return nil, err
	}
	dest := vnet.TCPDestination(vnet.ParseAddress(*remoteAddr), port)
	if *mode == "quic" {
		return dialQUICPackets(ctx, dest, c.settings)
	}
	ctx = session.ContextWithOutbound(ctx, &session.Outbound{Target: vnet.UDPDestination(vnet.LocalHostIP, 1)})
	conn, err := hysteria2.Dial(ctx, dest, c.settings)
	if err != nil {
		return nil, err
	}
	hy, ok := conn.(*hysteria2.HyConn)
	if !ok || !hy.IsUDPExtension {
		_ = conn.Close()
		return nil, fmt.Errorf("Hysteria2 UDP extension unavailable")
	}
	return &hyPacketTunnel{hy}, nil
}

func (c *udpClient) serve() {
	defer c.wg.Done()
	var mu sync.Mutex
	sessions := make(map[string]chan []byte)
	buf := make([]byte, 65535)
	for {
		n, addr, err := c.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		if n > maxUDPPayload {
			continue
		}
		key := addr.String()
		mu.Lock()
		queue := sessions[key]
		if queue == nil && len(sessions) < maxUDPSessions {
			queue = make(chan []byte, 32)
			sessions[key] = queue
			c.wg.Add(1)
			go func(addr net.Addr, key string, queue chan []byte) {
				defer c.wg.Done()
				defer func() { mu.Lock(); delete(sessions, key); mu.Unlock() }()
				c.associate(addr, queue)
			}(addr, key, queue)
		}
		mu.Unlock()
		if queue != nil {
			select {
			case queue <- append([]byte{}, buf[:n]...):
			default:
			}
		}
	}
}

func (c *udpClient) associate(addr net.Addr, queue <-chan []byte) {
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	tunnel, err := c.dial(ctx)
	if err != nil {
		logWarn("UDP tunnel failed:", err)
		return
	}
	defer tunnel.Close()
	activity := make(chan struct{}, 1)
	go func() {
		defer cancel()
		for {
			data, err := tunnel.ReadPacket()
			if err != nil {
				return
			}
			if _, err := c.conn.WriteTo(data, addr); err != nil {
				return
			}
			select {
			case activity <- struct{}{}:
			default:
			}
		}
	}()
	timer := time.NewTimer(udpIdleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-activity:
			timer.Reset(udpIdleTimeout)
		case data := <-queue:
			if err := tunnel.WritePacket(data); err != nil {
				return
			}
			timer.Reset(udpIdleTimeout)
		}
	}
}

func relayUDPPackets(tunnel packetTunnel, target string) {
	defer tunnel.Close()
	conn, err := net.Dial("udp", target)
	if err != nil {
		logWarn("UDP destination failed:", err)
		return
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(udpIdleTimeout))
	go func() {
		defer conn.Close()
		for {
			data, err := tunnel.ReadPacket()
			if err != nil {
				return
			}
			if len(data) > maxUDPPayload {
				continue
			}
			if _, err := conn.Write(data); err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(udpIdleTimeout))
		}
	}()
	buf := make([]byte, 65535)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		if err := tunnel.WritePacket(buf[:n]); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(udpIdleTimeout))
	}
}

func init() {
	// Keep the standard TCP stream implementations. UDP-enabled listeners
	// intercept native packet sessions before they reach the TCP inbound.
	if err := internet.RegisterTransportDialer("quic-udp", vquic.Dial); err != nil {
		panic(err)
	}
	if err := internet.RegisterTransportListener("quic-udp", listenQUICPackets); err != nil {
		panic(err)
	}
	if err := internet.RegisterTransportDialer("hysteria2-udp", hysteria2.Dial); err != nil {
		panic(err)
	}
	if err := internet.RegisterTransportListener("hysteria2-udp", listenHyPackets); err != nil {
		panic(err)
	}
}

func listenHyPackets(ctx context.Context, addr vnet.Address, port vnet.Port, settings *internet.MemoryStreamConfig, handler internet.ConnHandler) (internet.Listener, error) {
	slots := make(chan struct{}, maxUDPSessions)
	target := net.JoinHostPort(*remoteAddr, *remotePort)
	return hysteria2.Listen(ctx, addr, port, settings, func(conn internet.Connection) {
		if hy, ok := conn.(*hysteria2.HyConn); ok && hy.IsUDPExtension {
			select {
			case slots <- struct{}{}:
				go func() { defer func() { <-slots }(); relayUDPPackets(&hyPacketTunnel{hy}, target) }()
			default:
				_ = hy.Close()
			}
			return
		}
		handler(conn)
	})
}
