/*
	Copyright NetFoundry Inc.

	Licensed under the Apache License, Version 2.0 (the "License");
	you may not use this file except in compliance with the License.
	You may obtain a copy of the License at

	https://www.apache.org/licenses/LICENSE-2.0

	Unless required by applicable law or agreed to in writing, software
	distributed under the License is distributed on an "AS IS" BASIS,
	WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
	See the License for the specific language governing permissions and
	limitations under the License.
*/

package channel

import (
	"crypto/x509"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openziti/identity"
	"github.com/openziti/transport/v2"
	"github.com/stretchr/testify/require"
)

// pipeHelloPeer adapts one end of a net.Pipe to transport.Conn and records whether it was closed.
type pipeHelloPeer struct {
	net.Conn
	closed atomic.Bool
}

func (p *pipeHelloPeer) Detail() *transport.ConnectionDetail   { return &transport.ConnectionDetail{} }
func (p *pipeHelloPeer) PeerCertificates() []*x509.Certificate { return nil }

func (p *pipeHelloPeer) Close() error {
	p.closed.Store(true)
	return p.Conn.Close()
}

// pipeAddress is a transport.Address whose dials return the dialer's end of a new net.Pipe and
// accept the hello on the other end. onDial, if set, runs at the start of each dial.
type pipeAddress struct {
	transport.Address
	onDial  func()
	peers   []*pipeHelloPeer
	remotes []net.Conn
}

func (a *pipeAddress) DialWithLocalBinding(string, string, *identity.TokenId, time.Duration, transport.Configuration) (transport.Conn, error) {
	if a.onDial != nil {
		a.onDial()
	}
	local, remote := net.Pipe()
	go replyToHello(remote, "conn-1")
	peer := &pipeHelloPeer{Conn: local}
	a.peers = append(a.peers, peer)
	a.remotes = append(a.remotes, remote)
	return peer, nil
}

func (a *pipeAddress) String() string { return "pipe" }

func (a *pipeAddress) closeAll() {
	for _, peer := range a.peers {
		_ = peer.Close()
	}
	for _, remote := range a.remotes {
		_ = remote.Close()
	}
}

// replyToHello reads a hello from conn and accepts it, assigning connectionId.
func replyToHello(conn net.Conn, connectionId string) {
	request, err := ReadV2(conn)
	if err != nil {
		return
	}
	response := NewResult(true, "")
	response.PutStringHeader(ConnectionIdHeader, connectionId)
	response.ReplyTo(request)
	if data, err := MarshalV2(response); err == nil {
		_, _ = conn.Write(data)
	}
}

// runBounded runs f and returns its error, failing the test if f has not returned within 5 seconds.
func runBounded(t *testing.T, f func() error) error {
	t.Helper()
	errC := make(chan error, 1)
	go func() { errC <- f() }()
	select {
	case err := <-errC:
		return err
	case <-time.After(5 * time.Second):
		require.FailNow(t, "did not return within 5 seconds")
		return nil
	}
}

func Test_reconnectingDialer_sendHello(t *testing.T) {
	dialer := &reconnectingDialer{
		identity: &identity.TokenId{Token: "test"},
		headers:  map[int32][]byte{},
	}

	// newPeer returns the dialer's end of a pipe and the listener's end.
	newPeer := func(t *testing.T) (*pipeHelloPeer, net.Conn) {
		t.Helper()
		local, remote := net.Pipe()
		t.Cleanup(func() {
			_ = local.Close()
			_ = remote.Close()
		})
		return &pipeHelloPeer{Conn: local}, remote
	}

	t.Run("a refused hello closes the peer", func(t *testing.T) {
		peer, remote := newPeer(t)
		go func() {
			_, _ = ReadV2(remote)
			_ = remote.Close()
		}()

		impl := newReconnectingImpl(peer, dialer, time.Second)
		require.Error(t, runBounded(t, func() error { return dialer.sendHello(impl) }))
		require.True(t, peer.closed.Load(), "peer must be closed when the hello is refused")
	})

	t.Run("a hello that is never answered times out and closes the peer", func(t *testing.T) {
		peer, remote := newPeer(t)
		go func() { _, _ = ReadV2(remote) }()

		impl := newReconnectingImpl(peer, dialer, 50*time.Millisecond)
		err := runBounded(t, func() error { return dialer.sendHello(impl) })
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout(), "expected a deadline error, got %v", err)
		require.True(t, peer.closed.Load(), "peer must be closed when the hello times out")
	})

	t.Run("an accepted hello leaves the peer open", func(t *testing.T) {
		peer, remote := newPeer(t)
		go replyToHello(remote, "conn-1")

		impl := newReconnectingImpl(peer, dialer, time.Second)
		require.NoError(t, runBounded(t, func() error { return dialer.sendHello(impl) }))
		require.False(t, peer.closed.Load(), "peer must stay open after a successful hello")
		require.Equal(t, "conn-1", impl.ConnectionId())
	})
}

func Test_reconnectingDialer_Reconnect(t *testing.T) {
	type fixture struct {
		address    *pipeAddress
		dialer     *reconnectingDialer
		impl       *reconnectingImpl
		reconnects atomic.Int32
	}

	// setup returns a dialer on a pipeAddress and an underlay whose connection has dropped.
	setup := func(t *testing.T) *fixture {
		t.Helper()
		f := &fixture{address: &pipeAddress{}}
		t.Cleanup(f.address.closeAll)

		f.dialer = &reconnectingDialer{
			identity:         &identity.TokenId{Token: "test"},
			endpoint:         f.address,
			headers:          map[int32][]byte{},
			reconnectHandler: func() { f.reconnects.Add(1) },
		}

		dropped, other := net.Pipe()
		_ = dropped.Close()
		_ = other.Close()
		f.impl = newReconnectingImpl(&pipeHelloPeer{Conn: dropped}, f.dialer, time.Second)
		return f
	}

	t.Run("a closed underlay stops without dialing", func(t *testing.T) {
		f := setup(t)
		require.NoError(t, f.impl.Close())

		err := runBounded(t, func() error { return f.dialer.Reconnect(f.impl) })
		require.IsType(t, ClosedError{}, err)
		require.Empty(t, f.address.peers, "a closed underlay must not dial")
		require.Zero(t, f.reconnects.Load())
	})

	t.Run("Rx ends with EOF and closes a connection made after the underlay closed", func(t *testing.T) {
		f := setup(t)
		f.address.onDial = func() { _ = f.impl.Close() }

		err := runBounded(t, func() error {
			_, err := f.impl.Rx()
			return err
		})
		require.ErrorIs(t, err, io.EOF)
		require.Len(t, f.address.peers, 1)
		require.True(t, f.address.peers[0].closed.Load(), "a connection made after close must be closed")
		require.Zero(t, f.reconnects.Load(), "the reconnect handler must not run for a closed underlay")
	})

	t.Run("Tx returns ClosedError when the underlay closes while reconnecting", func(t *testing.T) {
		f := setup(t)
		f.address.onDial = func() { _ = f.impl.Close() }

		err := runBounded(t, func() error { return f.impl.Tx(NewMessage(1000, nil)) })
		require.IsType(t, ClosedError{}, err)
		require.Len(t, f.address.peers, 1)
		require.True(t, f.address.peers[0].closed.Load(), "a connection made after close must be closed")
	})

	t.Run("a reconnect while open keeps the new connection", func(t *testing.T) {
		f := setup(t)

		require.NoError(t, runBounded(t, func() error { return f.dialer.Reconnect(f.impl) }))
		require.Len(t, f.address.peers, 1)
		require.False(t, f.address.peers[0].closed.Load(), "the new connection must stay open")
		require.Same(t, f.address.peers[0], f.impl.peer)
		require.EqualValues(t, 1, f.reconnects.Load())
	})
}
