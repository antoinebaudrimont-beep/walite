package wa

import (
	"context"
	"errors"
	"net"
	"net/http"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

var (
	ErrConnectionClientOutdated = errors.New("WhatsApp rejected the client as outdated (405)")
	ErrConnectionAuthentication = errors.New("WhatsApp authentication was rejected")
	ErrConnectionLoggedOut      = errors.New("WhatsApp reported that the linked session was logged out")
	ErrConnectionNetwork        = errors.New("network connection to WhatsApp failed or closed")
	ErrConnectionTimeout        = errors.New("connection to WhatsApp timed out")
)

// connectionDiagnostic returns only fixed text. Transport errors and protocol
// events can carry URLs, account identifiers or server-provided text.
func connectionDiagnostic(cause error) error {
	for _, diagnostic := range [...]error{
		ErrConnectionClientOutdated, ErrConnectionAuthentication, ErrConnectionLoggedOut,
		ErrConnectionNetwork, ErrConnectionTimeout,
	} {
		if errors.Is(cause, diagnostic) {
			return diagnostic
		}
	}
	var status socket.ErrWithStatusCode
	if errors.As(cause, &status) {
		switch status.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return ErrConnectionAuthentication
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return ErrConnectionTimeout
		}
	}
	var networkError net.Error
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, whatsmeow.ErrHandshakeTimeout) ||
		(errors.As(cause, &networkError) && networkError.Timeout()) {
		return ErrConnectionTimeout
	}
	if errors.Is(cause, store.ErrDeviceDeleted) {
		return ErrConnectionLoggedOut
	}
	var operation *net.OpError
	var dns *net.DNSError
	if errors.Is(cause, socket.ErrDialFailed) || errors.Is(cause, socket.ErrSocketClosed) ||
		errors.As(cause, &operation) || errors.As(cause, &dns) {
		return ErrConnectionNetwork
	}
	return nil
}

func connectFailureDiagnostic(reason events.ConnectFailureReason) error {
	switch {
	case reason == events.ConnectFailureClientOutdated:
		return ErrConnectionClientOutdated
	case reason.IsLoggedOut():
		return ErrConnectionLoggedOut
	case reason == events.ConnectFailureCATExpired, reason == events.ConnectFailureCATInvalid:
		return ErrConnectionAuthentication
	default:
		return nil
	}
}
