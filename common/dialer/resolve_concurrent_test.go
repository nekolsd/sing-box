package dialer

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"

	"github.com/stretchr/testify/require"
)

type concurrentDNSRouter struct {
	adapter.DNSRouter
	addresses []netip.Addr
}

func (r *concurrentDNSRouter) Lookup(context.Context, string, adapter.DNSQueryOptions) ([]netip.Addr, error) {
	return r.addresses, nil
}

func TestConcurrentFastOpenWritesAfterWinnerSelected(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	destination := M.SocksaddrFromNet(listener.Addr())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = service.ContextWith[adapter.DNSRouter](ctx, &concurrentDNSRouter{addresses: []netip.Addr{
		netip.MustParseAddr("127.0.0.2"), destination.Addr,
	}})
	d := NewResolveDialer(ctx, &DefaultDialer{}, false, true, "", adapter.DNSQueryOptions{}, 0)
	conn, err := d.DialContext(ctx, "tcp", M.Socksaddr{Fqdn: "example.test", Port: destination.Port})
	require.NoError(t, err)
	defer conn.Close()
	// The unreachable address must not win merely because its TFO connection
	// was constructed before any TCP handshake took place.
	require.Equal(t, destination.String(), conn.RemoteAddr().String())
	accepted, err := listener.Accept()
	require.NoError(t, err)
	defer accepted.Close()
	require.NoError(t, accepted.SetDeadline(time.Now().Add(time.Second)))
	_, err = conn.Write([]byte("hello"))
	require.NoError(t, err)
	payload := make([]byte, 5)
	_, err = io.ReadFull(accepted, payload)
	require.NoError(t, err)
	require.Equal(t, "hello", string(payload))
}

func TestConcurrentFastOpenSingleAddressRemainsLazy(t *testing.T) {
	conn, err := DialTCPConcurrent(t.Context(), &DefaultDialer{}, N.NetworkTCP, M.ParseSocksaddr("example.test:443"), []netip.Addr{netip.MustParseAddr("192.0.2.1")})
	require.NoError(t, err)
	defer conn.Close()
	slow, ok := conn.(*slowOpenConn)
	require.True(t, ok)
	require.Nil(t, slow.conn.Load())
	require.NoError(t, slow.ctx.Err())
}

func TestResolveConcurrentUsesInstanceLoggerAndSkipsSingleAddressLog(t *testing.T) {
	t.Run("single_address_tfo_no_winner_log", func(t *testing.T) {
		var buf bytes.Buffer
		factory := log.NewDefaultFactory(t.Context(), log.Formatter{DisableColors: true}, &buf, "", nil, false)
		require.NoError(t, factory.Start())
		t.Cleanup(func() { _ = factory.Close() })

		ctx := service.ContextWith[log.Factory](t.Context(), factory)
		ctx = service.ContextWith[adapter.DNSRouter](ctx, &concurrentDNSRouter{
			addresses: []netip.Addr{netip.MustParseAddr("192.0.2.1")},
		})
		d := NewResolveDialer(ctx, &DefaultDialer{}, false, true, "", adapter.DNSQueryOptions{}, 0)
		conn, err := d.DialContext(ctx, N.NetworkTCP, M.ParseSocksaddr("single.test:443"))
		require.NoError(t, err)
		defer conn.Close()
		require.NotContains(t, buf.String(), "tcp concurrent dial")
	})

	t.Run("multi_address_logs_to_instance_logger", func(t *testing.T) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		dest := M.SocksaddrFromNet(listener.Addr())

		var buf bytes.Buffer
		factory := log.NewDefaultFactory(t.Context(), log.Formatter{DisableColors: true}, &buf, "", nil, false)
		require.NoError(t, factory.Start())
		t.Cleanup(func() { _ = factory.Close() })

		ctx := service.ContextWith[log.Factory](t.Context(), factory)
		ctx = service.ContextWith[adapter.DNSRouter](ctx, &concurrentDNSRouter{
			addresses: []netip.Addr{netip.MustParseAddr("127.0.0.2"), dest.Addr},
		})
		d := NewResolveDialer(ctx, &DefaultDialer{}, false, true, "", adapter.DNSQueryOptions{}, 0)
		conn, err := d.DialContext(ctx, N.NetworkTCP, M.Socksaddr{Fqdn: "race.test", Port: dest.Port})
		require.NoError(t, err)
		defer conn.Close()
		require.Contains(t, buf.String(), "tcp concurrent dial race.test: winner "+dest.String())
	})
}

type networkDialCall struct {
	addresses []netip.Addr
	strategy  *C.NetworkStrategy
	delay     time.Duration
}

type concurrentNetworkDialer struct {
	ParallelNetworkDialer
	access sync.Mutex
	calls  []networkDialCall
	wait   sync.WaitGroup
}

func (d *concurrentNetworkDialer) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return &trackedConn{}, nil
}

func (d *concurrentNetworkDialer) DialParallelNetwork(_ context.Context, _ string, _ M.Socksaddr, destinationAddresses []netip.Addr, strategy *C.NetworkStrategy, fallbackDelay time.Duration) (net.Conn, error) {
	d.access.Lock()
	d.calls = append(d.calls, networkDialCall{destinationAddresses, strategy, fallbackDelay})
	d.access.Unlock()
	d.wait.Done()
	return &trackedConn{}, nil
}

func (d *concurrentNetworkDialer) ListenSerialNetworkPacket(_ context.Context, _ M.Socksaddr, destinationAddresses []netip.Addr, strategy *C.NetworkStrategy) (net.PacketConn, netip.Addr, error) {
	d.calls = append(d.calls, networkDialCall{addresses: destinationAddresses, strategy: strategy})
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	return conn, netip.Addr{}, err
}

func TestResolveConcurrentPreservesInterfaceParameters(t *testing.T) {
	for _, destination := range []string{"example.test:443", "192.0.2.1:443"} {
		t.Run(destination, func(t *testing.T) {
			resolved := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
			ctx := service.ContextWith[adapter.DNSRouter](t.Context(), &concurrentDNSRouter{addresses: resolved})
			upstream := new(concurrentNetworkDialer)
			expectedCalls := 1
			if M.ParseSocksaddr(destination).IsDomain() {
				expectedCalls = 2
			}
			upstream.wait.Add(expectedCalls)
			d := NewResolveDialer(ctx, upstream, true, true, "", adapter.DNSQueryOptions{}, 0).(ParallelNetworkDialer)
			strategy := C.NetworkStrategyFallback
			conn, err := d.DialParallelNetwork(ctx, "tcp", M.ParseSocksaddr(destination), nil, &strategy, time.Second)
			require.NoError(t, err)
			defer conn.Close()
			upstream.wait.Wait()
			require.Len(t, upstream.calls, expectedCalls)
			for _, call := range upstream.calls {
				require.Equal(t, &strategy, call.strategy)
				require.Equal(t, time.Second, call.delay)
				if M.ParseSocksaddr(destination).IsDomain() {
					require.Len(t, call.addresses, 1)
				}
			}
		})
	}
}

func TestResolvePacketPreservesInterfaceParameters(t *testing.T) {
	ctx := service.ContextWith[adapter.DNSRouter](t.Context(), &concurrentDNSRouter{})
	upstream := new(concurrentNetworkDialer)
	d := NewResolveDialer(ctx, upstream, true, true, "", adapter.DNSQueryOptions{}, 0).(ParallelNetworkDialer)
	strategy := C.NetworkStrategyFallback
	conn, _, err := d.ListenSerialNetworkPacket(ctx, M.ParseSocksaddr("192.0.2.1:53"), nil, &strategy)
	require.NoError(t, err)
	defer conn.Close()
	require.Equal(t, []networkDialCall{{strategy: &strategy}}, upstream.calls)
}
