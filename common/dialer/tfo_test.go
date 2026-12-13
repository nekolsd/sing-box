package dialer

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"

	"github.com/database64128/tfo-go/v2"
	"github.com/stretchr/testify/require"
)

func TestSlowOpenConnCloseDuringWriteClosesUnderlyingTCPConn(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	destination := M.SocksaddrFromNet(listener.Addr())
	tfoDialer := &tfo.Dialer{}

	for range 32 {
		rawConn, err := DialSlowContext(tfoDialer, t.Context(), "", "tcp4", destination)
		require.NoError(t, err)
		slowConn := rawConn.(*slowOpenConn)

		var acceptedConn net.Conn
		acceptDone := make(chan struct{})
		go func() {
			defer close(acceptDone)
			_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond))
			c, acceptErr := listener.Accept()
			if acceptErr == nil {
				acceptedConn = c
			}
		}()

		var wg sync.WaitGroup
		wg.Go(func() {
			_, _ = slowConn.Write(nil)
		})
		wg.Go(func() {
			_ = slowConn.Close()
			// Once Close returns, a subsequent Write must never succeed on a published TCPConn.
			if n, err := slowConn.Write([]byte("x")); err == nil || n != 0 {
				t.Errorf("post-Close Write unexpectedly succeeded: n=%d err=%v", n, err)
			}
		})
		wg.Wait()
		<-acceptDone

		if tcpConn := slowConn.conn.Load(); tcpConn != nil {
			// If DialContext published a TCPConn before/during Close, it must be closed.
			_, writeErr := tcpConn.Write([]byte("x"))
			require.Error(t, writeErr, "cancelled slowOpenConn underlying TCPConn must be closed")
		}
		if acceptedConn != nil {
			_ = acceptedConn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			var buf [1]byte
			n, readErr := acceptedConn.Read(buf[:])
			require.Zero(t, n)
			require.Error(t, readErr)
			_ = acceptedConn.Close()
		}
	}
}

func TestSlowOpenConnWriteToCloseNoDataRace(t *testing.T) {
	// Dial a non-routable / refused or delayed address while WriteTo waits and Close cancels.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	destination := M.SocksaddrFromNet(listener.Addr())
	require.NoError(t, listener.Close())

	tfoDialer := &tfo.Dialer{
		Dialer: net.Dialer{Timeout: time.Second},
	}

	for range 32 {
		ctx, cancel := context.WithCancel(t.Context())
		rawConn, err := DialSlowContext(tfoDialer, ctx, "", "tcp4", destination)
		require.NoError(t, err)
		slowConn := rawConn.(*slowOpenConn)

		writeToErrCh := make(chan error, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			_, copyErr := slowConn.WriteTo(io.Discard)
			writeToErrCh <- copyErr
		})
		wg.Go(func() {
			_, _ = slowConn.Write([]byte("ping"))
		})
		wg.Go(func() {
			_ = slowConn.Close()
			cancel()
		})
		wg.Wait()

		copyErr := <-writeToErrCh
		require.Error(t, copyErr)
	}
}
