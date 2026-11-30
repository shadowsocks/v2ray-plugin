package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	vnet "github.com/v2fly/v2ray-core/v5/common/net"
	"github.com/v2fly/v2ray-core/v5/transport/internet"
	"github.com/v2fly/v2ray-core/v5/transport/internet/tls"
)

// Plugin packet protocol v1: uint32 packet ID, uint16 fragment index,
// uint16 fragment count, then up to 1000 bytes of payload. It runs only in
// QUIC DATAGRAM frames. Missing fragments expire; they are never retransmitted.
const quicPacketALPN = "v2ray-plugin-udp/1"
const quicFragmentSize = 1000

type partialPacket struct {
	created  time.Time
	parts    [][]byte
	received int
}

type quicPacketTunnel struct {
	conn      *quic.Conn
	transport *quic.Transport
	socket    net.PacketConn
	nextID    uint32
	partial   map[uint32]*partialPacket
	once      sync.Once
}

func (t *quicPacketTunnel) Close() error {
	t.once.Do(func() {
		_ = t.conn.CloseWithError(0, "")
		if t.transport != nil {
			_ = t.transport.Close()
		}
		if t.socket != nil {
			_ = t.socket.Close()
		}
	})
	return nil
}

func (t *quicPacketTunnel) WritePacket(data []byte) error {
	if len(data) > maxUDPPayload {
		return fmt.Errorf("UDP payload too large: %d", len(data))
	}
	t.nextID++
	count := (len(data) + quicFragmentSize - 1) / quicFragmentSize
	if count == 0 {
		count = 1
	}
	for i := 0; i < count; i++ {
		end := min((i+1)*quicFragmentSize, len(data))
		frame := make([]byte, 8+end-i*quicFragmentSize)
		binary.BigEndian.PutUint32(frame, t.nextID)
		binary.BigEndian.PutUint16(frame[4:], uint16(i))
		binary.BigEndian.PutUint16(frame[6:], uint16(count))
		copy(frame[8:], data[i*quicFragmentSize:end])
		if err := t.conn.SendDatagram(frame); err != nil {
			return err
		}
	}
	return nil
}

func (t *quicPacketTunnel) ReadPacket() ([]byte, error) {
	if t.partial == nil {
		t.partial = make(map[uint32]*partialPacket)
	}
	for {
		frame, err := t.conn.ReceiveDatagram(t.conn.Context())
		if err != nil {
			return nil, err
		}
		if len(frame) < 8 || len(frame) > 8+quicFragmentSize {
			continue
		}
		id := binary.BigEndian.Uint32(frame)
		index, count := int(binary.BigEndian.Uint16(frame[4:])), int(binary.BigEndian.Uint16(frame[6:]))
		if count < 1 || count > (maxUDPPayload+quicFragmentSize-1)/quicFragmentSize || index >= count {
			continue
		}
		payload := frame[8:]
		if index < count-1 && len(payload) != quicFragmentSize {
			continue
		}
		if index == count-1 && (count-1)*quicFragmentSize+len(payload) > maxUDPPayload {
			continue
		}
		now := time.Now()
		for key, p := range t.partial {
			if now.Sub(p.created) > 5*time.Second {
				delete(t.partial, key)
			}
		}
		if count == 1 {
			return payload, nil
		}
		p := t.partial[id]
		if p == nil {
			if len(t.partial) >= 8 {
				// Evict the oldest incomplete packet to bound reassembly memory.
				var oldest uint32
				var stamp time.Time
				for key, entry := range t.partial {
					if stamp.IsZero() || entry.created.Before(stamp) {
						oldest, stamp = key, entry.created
					}
				}
				delete(t.partial, oldest)
			}
			p = &partialPacket{created: now, parts: make([][]byte, count)}
			t.partial[id] = p
		}
		if len(p.parts) != count || p.parts[index] != nil {
			continue
		}
		p.parts[index] = append([]byte{}, payload...)
		p.received++
		if p.received == count {
			data := make([]byte, 0, count*quicFragmentSize)
			for _, part := range p.parts {
				data = append(data, part...)
			}
			delete(t.partial, id)
			return data, nil
		}
	}
}

func dialQUICPackets(ctx context.Context, dest vnet.Destination, settings *internet.MemoryStreamConfig) (packetTunnel, error) {
	addr, err := net.ResolveUDPAddr("udp", dest.NetAddr())
	if err != nil {
		return nil, err
	}
	bind := &net.UDPAddr{IP: net.IPv4zero}
	if addr.IP.To4() == nil {
		bind.IP = net.IPv6zero
	}
	socket, err := internet.ListenSystemPacket(ctx, bind, settings.SocketSettings)
	if err != nil {
		return nil, err
	}
	tr := &quic.Transport{Conn: socket, ConnectionIDLength: 4}
	tlsConfig := tls.ConfigFromStreamSettings(settings)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, addr, tlsConfig.GetTLSConfig(tls.WithDestination(dest), tls.WithNextProto(quicPacketALPN)), &quic.Config{EnableDatagrams: true, MaxIdleTimeout: udpIdleTimeout, KeepAlivePeriod: 15 * time.Second})
	if err != nil {
		_ = tr.Close()
		_ = socket.Close()
		return nil, err
	}
	if !conn.ConnectionState().SupportsDatagrams.Remote {
		_ = conn.CloseWithError(0, "UDP unavailable")
		_ = tr.Close()
		_ = socket.Close()
		return nil, fmt.Errorf("server does not support QUIC datagrams")
	}
	return &quicPacketTunnel{conn: conn, transport: tr, socket: socket}, nil
}

type quicPacketListener struct {
	listener  *quic.Listener
	transport *quic.Transport
	socket    net.PacketConn
	once      sync.Once
}

func (l *quicPacketListener) Addr() net.Addr { return l.listener.Addr() }
func (l *quicPacketListener) Close() error {
	l.once.Do(func() { _ = l.listener.Close(); _ = l.transport.Close(); _ = l.socket.Close() })
	return nil
}

type quicStreamConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *quicStreamConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *quicStreamConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
func (c *quicStreamConn) Close() error         { c.CancelRead(0); return c.Stream.Close() }

func listenQUICPackets(ctx context.Context, address vnet.Address, port vnet.Port, settings *internet.MemoryStreamConfig, handler internet.ConnHandler) (internet.Listener, error) {
	if !address.Family().IsIP() {
		return nil, fmt.Errorf("QUIC listen address must be an IP")
	}
	socket, err := internet.ListenSystemPacket(ctx, &net.UDPAddr{IP: address.IP(), Port: int(port)}, settings.SocketSettings)
	if err != nil {
		return nil, err
	}
	tr := &quic.Transport{Conn: socket, ConnectionIDLength: 4}
	tlsConfig := tls.ConfigFromStreamSettings(settings)
	listener, err := tr.Listen(tlsConfig.GetTLSConfig(tls.WithNextProto("h3", quicPacketALPN)), &quic.Config{EnableDatagrams: true, MaxIdleTimeout: udpIdleTimeout, KeepAlivePeriod: 15 * time.Second, MaxIncomingStreams: 32, MaxIncomingUniStreams: -1})
	if err != nil {
		_ = tr.Close()
		_ = socket.Close()
		return nil, err
	}
	l := &quicPacketListener{listener: listener, transport: tr, socket: socket}
	target := net.JoinHostPort(*remoteAddr, *remotePort)
	slots := make(chan struct{}, maxUDPSessions)
	go func() {
		for {
			conn, err := listener.Accept(context.Background())
			if err != nil {
				return
			}
			if conn.ConnectionState().TLS.NegotiatedProtocol == quicPacketALPN {
				select {
				case slots <- struct{}{}:
					go func() { defer func() { <-slots }(); relayUDPPackets(&quicPacketTunnel{conn: conn}, target) }()
				default:
					_ = conn.CloseWithError(0, "UDP session limit")
				}
				continue
			}
			go func() {
				for {
					stream, err := conn.AcceptStream(conn.Context())
					if err != nil {
						return
					}
					handler(&quicStreamConn{Stream: stream, conn: conn})
				}
			}()
		}
	}()
	return l, nil
}
