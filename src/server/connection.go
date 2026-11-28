package server

// =============================================================================
// ESSENTIAL PROCESS:
// Handles individual SafeSocket TCP client connections, stable identity resolution,
// and persistent Cap'n Proto notification frame ingestion.
// Failure Policy: Drop malformed frames with ERROR log; prune idle connections after
// 10m; exit cleanly without spurious errors on EOF or server shutdown.
//
// DATA FLOW:
// 1. Extract client identity from SafeSocket handshake and log canonical LOGON.
// 2. Enforce 10-minute idle timeout to prune zombie connections.
// 3. Read framed packed Cap'n Proto messages using ReadMessage() and record wiretap.
// 4. Forward deserialized NotifMessage structs to the Notifier core and log LOGOUT on exit.
//
// KEY PARAMETERS:
// - sock: The active transport connection from safe-socket.
// - clientName: Resolved stable identity (<service>-<host>) of the connected peer.
// =============================================================================

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	notifier "github.com/Bastien-Antigravity/notif-server/src/core"

	toolbox_wiretap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	safesocket "github.com/Bastien-Antigravity/safe-socket"
	socket_interfaces "github.com/Bastien-Antigravity/safe-socket/src/interfaces"
)

// -----------------------------------------------------------------------------

func isClosedConnError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	return strings.Contains(err.Error(), "use of closed network connection")
}

// -----------------------------------------------------------------------------

func (s *Server) handleConnection(sock socket_interfaces.TransportConnection) {
	defer sock.Close()

	// 1. Extract Client Identity from Handshake
	identity := safesocket.GetIdentity(sock)
	if identity == nil {
		s.Logger.Error("Connection does not have a Handshake identity")
		return
	}

	name, _ := identity.FromName()
	address, _ := identity.FromAddress()

	// Stable Identity Resolution: Strip port from address if present
	if host, _, err := net.SplitHostPort(address); err == nil {
		address = host
	}
	clientName := fmt.Sprintf("%s-%s", name, address)

	s.Logger.Logon("Client identified: %s", clientName)
	defer s.Logger.Logout("Client disconnected: %s", clientName)

	// Set a 10-minute idle timeout to clean up zombie connections
	_ = sock.SetIdleTimeout(10 * time.Minute)

	// 2. Message Loop
	for {
		data, err := sock.ReadMessage()
		if err != nil {
			select {
			case <-s.shutdown:
				return
			default:
			}
			if !isClosedConnError(err) {
				s.Logger.Error("Read error from %s: %v", clientName, err)
			}
			return
		}

		msg, err := notifier.DeserializeNotifMsg(data)
		if err != nil {
			s.Logger.Error("Error deserializing message from %s: %v", clientName, err)
			continue
		}

		if toolbox_wiretap.IsEnabled() {
			toolbox_wiretap.RecordEvent(
				clientName,
				"notif_server",
				"SAFESOCKET",
				"SafeSocket/TCP (Cap'n Proto)",
				"NotifierMsg",
				"frame",
				"inbound",
				msg.Level,
				len(data),
				0,
				false,
				false,
			)
		}

		if err := s.Notifier.Notify(msg); err != nil {
			s.Logger.Warning("Failed to queue message from %s: %v", clientName, err)
		}
	}
}
