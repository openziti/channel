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

	// sendHello runs the hello, failing the test instead of hanging if it never returns.
	sendHello := func(t *testing.T, impl *reconnectingImpl) error {
		t.Helper()
		errC := make(chan error, 1)
		go func() { errC <- dialer.sendHello(impl) }()
		select {
		case err := <-errC:
			return err
		case <-time.After(5 * time.Second):
			require.FailNow(t, "sendHello did not return")
			return nil
		}
	}

	t.Run("a refused hello closes the peer", func(t *testing.T) {
		peer, remote := newPeer(t)
		go func() {
			_, _ = ReadV2(remote)
			_ = remote.Close()
		}()

		impl := newReconnectingImpl(peer, dialer, time.Second)
		require.Error(t, sendHello(t, impl))
		require.True(t, peer.closed.Load(), "peer must be closed when the hello is refused")
	})

	t.Run("a hello that is never answered times out and closes the peer", func(t *testing.T) {
		peer, remote := newPeer(t)
		go func() { _, _ = ReadV2(remote) }()

		impl := newReconnectingImpl(peer, dialer, 50*time.Millisecond)
		err := sendHello(t, impl)
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout(), "expected a deadline error, got %v", err)
		require.True(t, peer.closed.Load(), "peer must be closed when the hello times out")
	})

	t.Run("an accepted hello leaves the peer open", func(t *testing.T) {
		peer, remote := newPeer(t)
		go func() {
			request, err := ReadV2(remote)
			if err != nil {
				return
			}
			response := NewResult(true, "")
			response.PutStringHeader(ConnectionIdHeader, "conn-1")
			response.ReplyTo(request)
			if data, err := MarshalV2(response); err == nil {
				_, _ = remote.Write(data)
			}
		}()

		impl := newReconnectingImpl(peer, dialer, time.Second)
		require.NoError(t, sendHello(t, impl))
		require.False(t, peer.closed.Load(), "peer must stay open after a successful hello")
		require.Equal(t, "conn-1", impl.ConnectionId())
	})
}
