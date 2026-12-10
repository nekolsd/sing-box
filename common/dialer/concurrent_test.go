package dialer

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type dialBehavior struct {
	delay     time.Duration
	err       error
	ignoreCtx bool
}

type testConcurrentDialer struct {
	behaviors map[string]dialBehavior

	connectionsMu sync.Mutex
	connections   []*trackedConn
	cancelCount   atomic.Int32
	barrier       dialBarrier
}

type dialBarrier struct {
	targets map[string]bool
	count   int32
	started atomic.Int32
	release chan struct{}
}

func (d *testConcurrentDialer) DialContext(ctx context.Context, _ string, destination M.Socksaddr) (net.Conn, error) {
	d.waitBarrier(destination.Addr.String())
	behavior, exists := d.behaviors[destination.Addr.String()]
	if !exists {
		return nil, errors.New("missing behavior")
	}
	if behavior.ignoreCtx {
		time.Sleep(behavior.delay)
	} else {
		select {
		case <-time.After(behavior.delay):
		case <-ctx.Done():
			d.cancelCount.Add(1)
			return nil, ctx.Err()
		}
	}
	if behavior.err != nil {
		return nil, behavior.err
	}
	conn := &trackedConn{}
	d.connectionsMu.Lock()
	d.connections = append(d.connections, conn)
	d.connectionsMu.Unlock()
	return conn, nil
}

func (d *testConcurrentDialer) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, errors.New("not implemented")
}

func (d *testConcurrentDialer) waitBarrier(address string) {
	if d.barrier.release == nil || !d.barrier.targets[address] {
		return
	}
	started := d.barrier.started.Add(1)
	if started == d.barrier.count {
		close(d.barrier.release)
	}
	<-d.barrier.release
}

func (d *testConcurrentDialer) snapshotConnections() []*trackedConn {
	d.connectionsMu.Lock()
	defer d.connectionsMu.Unlock()
	return slices.Clone(d.connections)
}

type trackedConn struct {
	closed atomic.Bool
}

func (c *trackedConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *trackedConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *trackedConn) Close() error                     { c.closed.Store(true); return nil }
func (c *trackedConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *trackedConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *trackedConn) SetDeadline(time.Time) error      { return nil }
func (c *trackedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *trackedConn) SetWriteDeadline(time.Time) error { return nil }

func TestDialTCPConcurrentCloseLoserConnections(t *testing.T) {
	dialer := &testConcurrentDialer{
		behaviors: map[string]dialBehavior{
			"198.18.0.1": {delay: 10 * time.Millisecond, ignoreCtx: true},
			"198.18.0.2": {delay: 120 * time.Millisecond, ignoreCtx: true},
			"198.18.0.3": {delay: 400 * time.Millisecond},
		},
		barrier: dialBarrier{
			targets: map[string]bool{
				"198.18.0.1": true,
				"198.18.0.2": true,
			},
			count:   2,
			release: make(chan struct{}),
		},
	}
	addresses := []netip.Addr{
		netip.MustParseAddr("198.18.0.1"),
		netip.MustParseAddr("198.18.0.2"),
		netip.MustParseAddr("198.18.0.3"),
	}
	destination := M.ParseSocksaddr("example.com:443")

	conn, err := DialTCPConcurrent(t.Context(), dialer, N.NetworkTCP, destination, addresses)
	if err != nil {
		t.Fatalf("DialTCPConcurrent returned error: %v", err)
	}

	winner, ok := conn.(*trackedConn)
	if !ok {
		t.Fatalf("unexpected winner conn type: %T", conn)
	}

	var connections []*trackedConn
	waitUntil(t, 700*time.Millisecond, func() bool {
		connections = dialer.snapshotConnections()
		return len(connections) >= 2
	})

	waitUntil(t, 500*time.Millisecond, func() bool {
		for _, connection := range connections {
			if connection == winner {
				continue
			}
			if !connection.closed.Load() {
				return false
			}
		}
		return true
	})

	if winner.closed.Load() {
		t.Fatal("winner connection should stay open")
	}
	_ = winner.Close()
}

func TestDialTCPConcurrentCancelInflightLoserDial(t *testing.T) {
	dialer := &testConcurrentDialer{
		behaviors: map[string]dialBehavior{
			"198.18.1.1": {delay: 10 * time.Millisecond, ignoreCtx: true},
			"198.18.1.2": {delay: 2 * time.Second},
		},
	}
	addresses := []netip.Addr{
		netip.MustParseAddr("198.18.1.1"),
		netip.MustParseAddr("198.18.1.2"),
	}
	destination := M.ParseSocksaddr("example.com:443")

	conn, err := DialTCPConcurrent(t.Context(), dialer, N.NetworkTCP, destination, addresses)
	if err != nil {
		t.Fatalf("DialTCPConcurrent returned error: %v", err)
	}
	_ = conn.Close()

	waitUntil(t, 700*time.Millisecond, func() bool {
		return dialer.cancelCount.Load() >= 1
	})
}

func TestDialTCPConcurrentAllFail(t *testing.T) {
	errA := errors.New("connect refused A")
	errB := errors.New("connect refused B")
	errC := errors.New("timeout C")
	dialer := &testConcurrentDialer{
		behaviors: map[string]dialBehavior{
			"198.18.2.1": {delay: 10 * time.Millisecond, err: errA},
			"198.18.2.2": {delay: 50 * time.Millisecond, err: errB},
			"198.18.2.3": {delay: 30 * time.Millisecond, err: errC},
		},
	}
	addresses := []netip.Addr{
		netip.MustParseAddr("198.18.2.1"),
		netip.MustParseAddr("198.18.2.2"),
		netip.MustParseAddr("198.18.2.3"),
	}
	destination := M.ParseSocksaddr("example.com:443")

	conn, err := DialTCPConcurrent(t.Context(), dialer, N.NetworkTCP, destination, addresses)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expected nil conn when all dials fail")
	}
	if err == nil {
		t.Fatal("expected error when all dials fail")
	}
	for _, target := range []error{errA, errB, errC} {
		if !errors.Is(err, target) {
			t.Fatalf("combined error should contain %v, got: %v", target, err)
		}
	}
	if connections := dialer.snapshotConnections(); len(connections) != 0 {
		t.Fatalf("expected no connections created, got %d", len(connections))
	}
}

func waitUntil(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestDialTCPConcurrentPreservesFamilyAndDeduplicates(t *testing.T) {
	t.Run("tcp6_rejects_ipv4_only", func(t *testing.T) {
		var calls int
		dial := func(_ context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
			calls++
			return &trackedConn{}, nil
		}
		conn, err := dialTCPConcurrent(t.Context(), dial, "tcp6", M.ParseSocksaddr("example.com:443"), []netip.Addr{
			netip.MustParseAddr("198.18.0.1"),
		})
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			t.Fatal("expected error for tcp6 with IPv4-only addresses")
		}
		if calls != 0 {
			t.Fatalf("expected 0 dial calls, got %d", calls)
		}
	})

	t.Run("tcp6_filters_and_preserves_network", func(t *testing.T) {
		var mu sync.Mutex
		var dialedNetworks []string
		var dialedAddrs []netip.Addr
		dial := func(_ context.Context, network string, target M.Socksaddr) (net.Conn, error) {
			mu.Lock()
			dialedNetworks = append(dialedNetworks, network)
			dialedAddrs = append(dialedAddrs, target.Addr)
			mu.Unlock()
			return &trackedConn{}, nil
		}
		v6 := netip.MustParseAddr("2001:db8::1")
		conn, err := dialTCPConcurrent(t.Context(), dial, "tcp6", M.ParseSocksaddr("example.com:443"), []netip.Addr{
			netip.MustParseAddr("198.18.0.1"),
			v6,
			v6,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = conn.Close()
		if len(dialedNetworks) != 1 || dialedNetworks[0] != "tcp6" {
			t.Fatalf("dialedNetworks = %v, want [tcp6]", dialedNetworks)
		}
		if len(dialedAddrs) != 1 || dialedAddrs[0] != v6 {
			t.Fatalf("dialedAddrs = %v, want [%v]", dialedAddrs, v6)
		}
	})

	t.Run("deduplicates_identical_addresses", func(t *testing.T) {
		var calls atomic.Int32
		dial := func(_ context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
			calls.Add(1)
			return &trackedConn{}, nil
		}
		ip := netip.MustParseAddr("198.18.0.9")
		conn, err := dialTCPConcurrent(t.Context(), dial, N.NetworkTCP, M.ParseSocksaddr("example.com:443"), []netip.Addr{
			ip, ip, ip, ip, ip, ip,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_ = conn.Close()
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected 1 dial call for 6 duplicate addresses, got %d", got)
		}
	})

	t.Run("unmaps_ipv4_mapped_ipv6_addresses", func(t *testing.T) {
		mapped := netip.MustParseAddr("::ffff:127.0.0.1")
		plain := netip.MustParseAddr("127.0.0.1")

		var dialedAddrs []netip.Addr
		dial := func(_ context.Context, network string, target M.Socksaddr) (net.Conn, error) {
			if network != "tcp4" {
				t.Errorf("unexpected network %q, want tcp4", network)
			}
			dialedAddrs = append(dialedAddrs, target.Addr)
			return &trackedConn{}, nil
		}
		conn, err := dialTCPConcurrent(t.Context(), dial, "tcp4", M.ParseSocksaddr("example.com:443"), []netip.Addr{mapped, plain})
		if err != nil {
			t.Fatalf("tcp4 with IPv4-mapped address failed: %v", err)
		}
		_ = conn.Close()
		if len(dialedAddrs) != 1 || dialedAddrs[0] != plain {
			t.Fatalf("dialedAddrs = %v, want [%v]", dialedAddrs, plain)
		}

		// IPv4-mapped address must NOT satisfy tcp6.
		conn, err = dialTCPConcurrent(t.Context(), dial, "tcp6", M.ParseSocksaddr("example.com:443"), []netip.Addr{mapped})
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil {
			t.Fatal("expected tcp6 to reject IPv4-mapped IPv4 address")
		}
	})
}
