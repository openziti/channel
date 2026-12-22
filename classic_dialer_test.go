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
	"errors"
	"net"
	"testing"
	"time"

	"github.com/openziti/identity"
	"github.com/openziti/transport/v2"
	"github.com/openziti/transport/v2/tcp"
	"github.com/stretchr/testify/require"
)

// fakeHelloPeer is a minimal transport.Conn for sendHello: it only needs the deadline
// and remote-address calls the handshake makes.
type fakeHelloPeer struct {
	transport.Conn
}

func (fakeHelloPeer) SetDeadline(time.Time) error { return nil }
func (fakeHelloPeer) RemoteAddr() net.Addr        { return &net.TCPAddr{} }

// fakeHelloUnderlay is a minimal classicUnderlay for sendHello with configurable Tx and Rx
// errors. Only the methods the handshake calls are implemented.
type fakeHelloUnderlay struct {
	Underlay
	txErr  error
	rxErr  error
	closed bool
}

func (f *fakeHelloUnderlay) Label() string                { return "fake" }
func (f *fakeHelloUnderlay) getPeer() transport.Conn      { return fakeHelloPeer{} }
func (f *fakeHelloUnderlay) init(string, string, Headers) {}
func (f *fakeHelloUnderlay) rxHello() (*Message, error)   { return nil, nil }
func (f *fakeHelloUnderlay) Tx(*Message) error            { return f.txErr }
func (f *fakeHelloUnderlay) Rx() (*Message, error)        { return nil, f.rxErr }
func (f *fakeHelloUnderlay) Close() error                 { f.closed = true; return nil }

// Test_sendHello_ClosesUnderlayOnFailure checks that every hello failure closes the underlay.
func Test_sendHello_ClosesUnderlayOnFailure(t *testing.T) {
	dialer := &classicDialer{
		identity: &identity.TokenId{Token: "test"},
		headers:  map[int32][]byte{},
	}

	t.Run("Tx failure closes underlay", func(t *testing.T) {
		u := &fakeHelloUnderlay{txErr: errors.New("tx boom")}
		err := dialer.sendHello(u, time.Now().Add(time.Second), nil)
		require.Error(t, err)
		require.True(t, u.closed, "underlay must be closed when Tx fails")
	})

	t.Run("Rx failure closes underlay", func(t *testing.T) {
		u := &fakeHelloUnderlay{rxErr: errors.New("rx boom")}
		err := dialer.sendHello(u, time.Now().Add(time.Second), nil)
		require.Error(t, err)
		require.True(t, u.closed, "underlay must be closed when Rx fails")
	})

	t.Run("BadMagicNumber failure closes underlay", func(t *testing.T) {
		u := &fakeHelloUnderlay{rxErr: BadMagicNumberError}
		err := dialer.sendHello(u, time.Now().Add(time.Second), nil)
		require.Error(t, err)
		require.True(t, u.closed, "underlay must be closed on invalid-header response")
	})
}

// Test_ClassicListener_AcceptsOtherValueUnderReplyForKeyInHello dials a classic listener with a hello
// carrying a one-byte value under the ReplyFor header key, as protocols that use that key for their
// own hello headers send. The listener must accept the hello and pass the header through unchanged.
func Test_ClassicListener_AcceptsOtherValueUnderReplyForKeyInHello(t *testing.T) {
	transport.AddAddressParser(tcp.AddressParser{})
	req := require.New(t)

	listenAddr, err := transport.ParseAddress("tcp:127.0.0.1:0")
	req.NoError(err)

	accepted := make(chan Underlay, 1)
	listener, err := NewClassicListenerF(&identity.TokenId{Token: "test-server"}, listenAddr,
		ListenerConfig{ConnectOptions: DefaultConnectOptions()}, func(underlay Underlay) { accepted <- underlay })
	req.NoError(err)
	defer func() { _ = listener.Close() }()

	socket, ok := listener.(*classicListener).socket.(net.Listener)
	req.True(ok, "the tcp transport should listen on a net.Listener")
	dialAddr, err := transport.ParseAddress("tcp:" + socket.Addr().String())
	req.NoError(err)

	dialer := NewClassicDialer(DialerConfig{
		Identity: &identity.TokenId{Token: "test-client"},
		Endpoint: dialAddr,
	})
	underlay, err := dialer.CreateWithHeaders(2*time.Second, map[int32][]byte{ReplyForHeader: {1}})
	req.NoError(err)
	defer func() { _ = underlay.Close() }()

	select {
	case listenerUnderlay := <-accepted:
		defer func() { _ = listenerUnderlay.Close() }()
		req.Equal([]byte{1}, listenerUnderlay.Headers()[ReplyForHeader])
	case <-time.After(2 * time.Second):
		req.Fail("listener did not accept the underlay")
	}
}
