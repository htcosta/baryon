// Package portfwd forwards ports of the host to an address of a guest, in userspace. It is how a
// published port reaches an instance on a baryon network: the daemon listens, and each connection (TCP)
// or conversation (UDP) is relayed to the instance's address. Listening happens before the guest starts,
// so a port that is already taken is an error at launch, not a surprise later.
package portfwd

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/htcosta/baryon/internal/instance"
)

const (
	dialTimeout = 5 * time.Second
	maxConns    = 1024 // open TCP connections per mapping
	maxSessions = 1024 // UDP peers per mapping
	udpIdle     = 60 * time.Second
	udpMax      = 64 << 10
)

// Mapping forwards Listen to Target. Proto is "tcp" or "udp"; both addresses are host:port.
type Mapping struct {
	Proto  string
	Listen string
	Target string
}

// ForPorts maps published ports to the same ports of a guest's address: the host side listens where the port
// says (HostIP:HostPort), the target is guest:GuestPort.
func ForPorts(ports []instance.PortMap, guest netip.Addr) []Mapping {
	maps := make([]Mapping, 0, len(ports))
	for _, p := range ports {
		maps = append(maps, Mapping{
			Proto:  p.Proto,
			Listen: net.JoinHostPort(p.HostIP, strconv.Itoa(int(p.HostPort))),
			Target: net.JoinHostPort(guest.String(), strconv.Itoa(int(p.GuestPort))),
		})
	}
	return maps
}

// Forwarder is a set of running mappings.
type Forwarder struct {
	logf    func(string, ...any)
	closers []io.Closer
	done    chan struct{}
	wg      sync.WaitGroup
	once    sync.Once
}

// Start listens for every mapping and starts relaying. It either binds them all or none: on an
// error everything already bound is closed again.
func Start(maps []Mapping, logf func(string, ...any)) (*Forwarder, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	f := &Forwarder{logf: logf, done: make(chan struct{})}
	for _, m := range maps {
		var err error
		switch m.Proto {
		case "tcp":
			err = f.startTCP(m)
		case "udp":
			err = f.startUDP(m)
		default:
			err = fmt.Errorf("unknown protocol %q", m.Proto)
		}
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("publish %s/%s: %w", m.Listen, m.Proto, err)
		}
	}
	return f, nil
}

// Close stops listening and ends every relayed connection.
func (f *Forwarder) Close() {
	if f == nil {
		return
	}
	f.once.Do(func() {
		close(f.done)
		for _, c := range f.closers {
			c.Close()
		}
	})
	f.wg.Wait()
}

func (f *Forwarder) startTCP(m Mapping) error {
	ln, err := net.Listen("tcp", m.Listen)
	if err != nil {
		return err
	}
	f.closers = append(f.closers, ln)
	sem := make(chan struct{}, maxConns)
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case sem <- struct{}{}:
			default:
				c.Close() // too many: refuse rather than exhaust the daemon
				continue
			}
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer func() { <-sem }()
				f.relayTCP(c, m.Target)
			}()
		}
	}()
	return nil
}

func (f *Forwarder) relayTCP(client net.Conn, target string) {
	defer client.Close()
	up, err := net.DialTimeout("tcp", target, dialTimeout)
	if err != nil {
		return // the guest is not listening (yet): the client sees the connection close
	}
	defer up.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() { // ends the relay when the forwarder closes
		select {
		case <-f.done:
			client.Close()
			up.Close()
		case <-stop:
		}
	}()
	var wg sync.WaitGroup
	half := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	}
	wg.Add(2)
	go half(up, client)
	go half(client, up)
	wg.Wait()
}

type udpSession struct {
	up   net.Conn
	last time.Time
}

func (f *Forwarder) startUDP(m Mapping) error {
	pc, err := net.ListenPacket("udp", m.Listen)
	if err != nil {
		return err
	}
	f.closers = append(f.closers, pc)
	var mu sync.Mutex
	sessions := map[string]*udpSession{}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		buf := make([]byte, udpMax)
		for {
			n, peer, err := pc.ReadFrom(buf)
			if err != nil {
				mu.Lock()
				for _, s := range sessions {
					s.up.Close()
				}
				mu.Unlock()
				return
			}
			key := peer.String()
			mu.Lock()
			s := sessions[key]
			if s == nil {
				if len(sessions) >= maxSessions {
					mu.Unlock()
					continue
				}
				up, err := net.DialTimeout("udp", m.Target, dialTimeout)
				if err != nil {
					mu.Unlock()
					continue
				}
				s = &udpSession{up: up, last: time.Now()}
				sessions[key] = s
				f.wg.Add(1)
				go func() { // replies go back to the peer that asked
					defer f.wg.Done()
					defer func() { mu.Lock(); delete(sessions, key); mu.Unlock(); up.Close() }()
					rb := make([]byte, udpMax)
					for {
						up.SetReadDeadline(time.Now().Add(udpIdle))
						n, err := up.Read(rb)
						if err != nil {
							var ne net.Error
							if errors.As(err, &ne) && ne.Timeout() {
								mu.Lock()
								idle := time.Since(s.last) >= udpIdle
								mu.Unlock()
								if !idle {
									continue
								}
							}
							return
						}
						_, _ = pc.WriteTo(rb[:n], peer)
					}
				}()
			}
			s.last = time.Now()
			up := s.up
			mu.Unlock()
			_, _ = up.Write(buf[:n])
		}
	}()
	return nil
}
