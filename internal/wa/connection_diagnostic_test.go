package wa

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/types/events"
)

func TestConnectionErrorsReportOnlySafeDiagnostics(t *testing.T) {
	const privateText = "synthetic private identifier and token"
	privateError := errors.New(privateText)
	for _, test := range []struct {
		name  string
		cause error
		want  error
	}{
		{"DNS failure", &net.DNSError{Err: privateText, Name: privateText}, ErrConnectionNetwork},
		{"network timeout", &net.DNSError{Err: privateText, Name: privateText, IsTimeout: true}, ErrConnectionTimeout},
		{"context deadline", context.DeadlineExceeded, ErrConnectionTimeout},
		{"handshake timeout", whatsmeow.ErrHandshakeTimeout, ErrConnectionTimeout},
		{"HTTP unauthorized", socket.ErrWithStatusCode{StatusCode: 401}, ErrConnectionAuthentication},
		{"HTTP 405 isn't protocol 405", errors.Join(socket.ErrDialFailed, socket.ErrWithStatusCode{StatusCode: 405}), ErrConnectionNetwork},
		{"unknown failure", privateError, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			message := (&connectionError{kind: ErrConnectionFailed, cause: errors.Join(privateError, test.cause)}).Error()
			want := ErrConnectionFailed.Error()
			if test.want != nil {
				want += ": " + test.want.Error()
			}
			if message != want || strings.Contains(message, privateText) {
				t.Fatalf("diagnostic did not match the fixed public message for %s", test.name)
			}
		})
	}
}

func TestConnectionReportsProtocolRejectionsAndKeepsThemWhenSocketCloses(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  any
		want error
	}{
		{"client outdated", &events.ClientOutdated{}, ErrConnectionClientOutdated},
		{"typed 405", &events.ConnectFailure{Reason: events.ConnectFailureClientOutdated}, ErrConnectionClientOutdated},
		{"logout", &events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureLoggedOut}, ErrConnectionLoggedOut},
		{"authentication", &events.ConnectFailure{Reason: events.ConnectFailureCATInvalid, Message: "private text"}, ErrConnectionAuthentication},
		{"token refresh", &events.CATRefreshError{Error: errors.New("private text")}, ErrConnectionAuthentication},
	} {
		t.Run(test.name, func(t *testing.T) {
			adapter := &whatsmeowConnectionClient{events: make(chan protocolEvent, 1)}
			adapter.handleEvent(test.raw)
			adapter.handleEvent(&events.Disconnected{})
			client := newFakeConnectionClient(true)
			client.events = adapter.events
			connection, _ := newConnection(client)
			err := connection.Run(t.Context())
			if !errors.Is(err, ErrConnectionFailed) || !errors.Is(err, test.want) ||
				err.Error() != ErrConnectionFailed.Error()+": "+test.want.Error() {
				t.Fatalf("wrong connection diagnostic for %s", test.name)
			}
		})
	}
}

func TestLinkedLoginTimeoutCoversDialAndWaitingForLogin(t *testing.T) {
	for _, blockDial := range []bool{false, true} {
		client := newFakeConnectionClient(true)
		if blockDial {
			client.connect = func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}
		}
		connection, _ := newConnection(client)
		if err := connection.run(t.Context(), 0); !errors.Is(err, ErrConnectionTimeout) {
			t.Fatalf("block dial %v: got %v, want the linked login timeout", blockDial, err)
		}
		if update := drainLastConnectionUpdate(connection.Updates()); update.State() != ConnectionFailed {
			t.Fatalf("block dial %v: state %v, want failed", blockDial, update.State())
		}
	}
}

func TestLinkedLoginSuccessDisarmsTimeoutWithoutCancelingSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newFakeConnectionClient(true)
		connected := make(chan struct{})
		var socketContext context.Context
		client.connect = func(ctx context.Context) error {
			socketContext = ctx
			client.events <- protocolEvent{kind: protocolConnected}
			return nil
		}
		connection, _ := newConnection(client)
		connection.afterPublish = func(update ConnectionUpdate) {
			if update.State() == ConnectionConnected {
				close(connected)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- connection.run(ctx, initialLoginTimeout) }()
		<-connected
		time.Sleep(2 * initialLoginTimeout) // Advances only the virtual clock.
		synctest.Wait()
		if socketContext.Err() != nil {
			t.Fatal("startup timer canceled an established socket")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("shutdown error = %v", err)
		}
		if socketContext.Err() != context.Canceled {
			t.Fatal("shutdown did not cancel the socket")
		}
	})
}

func TestLinkedLoginDoesNotPublishReadyAfterParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newFakeConnectionClient(true)
	client.connect = func(context.Context) error {
		cancel()
		client.events <- protocolEvent{kind: protocolConnected}
		return nil
	}
	connection, _ := newConnection(client)
	connection.afterPublish = func(update ConnectionUpdate) {
		if update.State() == ConnectionConnected {
			t.Error("published ready after cancellation")
		}
	}
	if err := connection.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown error = %v", err)
	}
}
