package server

// =============================================================================
// ESSENTIAL PROCESS:
// Initializes and manages the dual-protocol notification server (TCP Cap'n Proto
// & gRPC Protobuf). Coordinates listener lifecycle, active client tracking, and
// deterministic teardown with the Notifier core.
// Failure Policy: Fail-Fast on listener bind failure; graceful connection close
// and WaitGroup synchronization on Stop().
//
// DATA FLOW:
// 1. Server starts and binds to configured TCP and gRPC addresses from AppConfig.
// 2. Accepts incoming SafeSocket TCP connections (Cap'n Proto) or gRPC calls.
// 3. Tracks active client sockets and closes all connections cleanly on Stop().
//
// KEY PARAMETERS:
// - AppConfig: Shared microservice configuration.
// - Notifier: The core dispatching engine.
// - Controller: Management control plane handler.
// =============================================================================

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/Bastien-Antigravity/notif-server/src/core"
	"github.com/Bastien-Antigravity/notif-server/src/grpc_control"
	notif_interfaces "github.com/Bastien-Antigravity/notif-server/src/interfaces"
	proto_msg "github.com/Bastien-Antigravity/notif-server/src/schemas/protobuf"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	"github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/network"
	factory "github.com/Bastien-Antigravity/safe-socket"
	socket_interfaces "github.com/Bastien-Antigravity/safe-socket/src/interfaces"
	socket_models "github.com/Bastien-Antigravity/safe-socket/src/models"
	"github.com/Bastien-Antigravity/universal-logger/src/interfaces"

	"google.golang.org/grpc"
)

// -----------------------------------------------------------------------------

// Server orchestrates the TCP and gRPC listeners for notif-server.
type Server struct {
	Logger     interfaces.Logger
	AppConfig  *toolbox_config.AppConfig
	Notifier   *core.Notifier
	Controller notif_interfaces.NotifController
	shutdown   chan struct{}
	stopOnce   sync.Once
	sockMu     sync.Mutex
	serverSock socket_interfaces.Socket
	clients    map[socket_interfaces.TransportConnection]struct{}
	connWg     sync.WaitGroup
	grpcMu     sync.Mutex
	grpcSrv    *network.GRPCServer
}

// -----------------------------------------------------------------------------

// NewServer creates a new Notification Server.
func NewServer(ac *toolbox_config.AppConfig, logger interfaces.Logger, notif *core.Notifier, controller notif_interfaces.NotifController) *Server {
	return &Server{
		AppConfig:  ac,
		Logger:     logger,
		Notifier:   notif,
		Controller: controller,
		shutdown:   make(chan struct{}),
		clients:    make(map[socket_interfaces.TransportConnection]struct{}),
	}
}

// -----------------------------------------------------------------------------

// Stop shuts down the gRPC server, TCP listener, and all active client connections,
// waiting for active client handlers to exit.
func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		close(s.shutdown)

		s.grpcMu.Lock()
		if s.grpcSrv != nil {
			s.grpcSrv.Stop()
		}
		s.grpcMu.Unlock()

		s.sockMu.Lock()
		if s.serverSock != nil {
			_ = s.serverSock.Close()
		}
		for conn := range s.clients {
			_ = conn.Close()
		}
		s.sockMu.Unlock()

		s.connWg.Wait()
	})
}

// -----------------------------------------------------------------------------

func hasProvisionedNotifTLSKeypair(localTLS toolbox_config.LocalTLSConfig) bool {
	certPath := strings.TrimSpace(localTLS.CertFile)
	keyPath := strings.TrimSpace(localTLS.KeyFile)
	if certPath == "" || keyPath == "" {
		return false
	}
	certInfo, certErr := os.Stat(certPath)
	keyInfo, keyErr := os.Stat(keyPath)
	return certErr == nil && !certInfo.IsDir() && keyErr == nil && !keyInfo.IsDir()
}

// -----------------------------------------------------------------------------

// Start listens for incoming TCP and gRPC connections.
func (s *Server) Start() error {
	// 1. Resolve TCP address from config using Toolbox
	tcpAddr, err := s.AppConfig.GetListenAddr("notif_server")
	if err != nil {
		s.Logger.Error("Failed to resolve bind address: %v", err)
		return fmt.Errorf("failed to resolve bind address: %w", err)
	}

	localTLS := s.AppConfig.GetLocalTLSConfig("notif_server")
	tlsMode := strings.TrimSpace(s.AppConfig.GetLocalString("tls.mode"))
	if tlsMode == "" {
		tlsMode = strings.TrimSpace(os.Getenv("BASTIEN_TLS_MODE"))
	}

	// 2. Prepare and start gRPC Server if configured
	if grpcAddr, err := s.AppConfig.GetGRPCListenAddr("notif_server"); err == nil && grpcAddr != "" {
		bindHost, _, splitErr := net.SplitHostPort(grpcAddr)
		if splitErr != nil {
			bindHost = grpcAddr
		}
		dynCreds, credErr := network.NewDynamicTransportCredentials(bindHost, network.TLSPolicy{
			Enabled:  hasProvisionedNotifTLSKeypair(localTLS),
			Mode:     tlsMode,
			LocalTLS: localTLS,
		})
		if credErr != nil {
			s.Logger.Error("Failed to initialize gRPC dynamic TLS credentials: %v", credErr)
			return fmt.Errorf("failed to initialize gRPC dynamic TLS credentials: %w", credErr)
		}

		s.grpcMu.Lock()
		s.grpcSrv = network.NewGRPCServerWithLogger(grpcAddr, s.Logger, grpc.Creds(dynCreds))
		proto_msg.RegisterNotifServiceServer(s.grpcSrv.Server, NewGRPCIngestServer(s.Notifier))
		controlImpl := grpc_control.NewControlService(s.Controller, s.Logger)
		grpc_control.RegisterNotifControlServiceServer(s.grpcSrv.Server, controlImpl)
		grpcSrv := s.grpcSrv
		s.grpcMu.Unlock()

		go func() {
			s.Logger.Info("Notification Server gRPC listening on %s", grpcAddr)
			if err := grpcSrv.Start(); err != nil {
				s.Logger.Error("gRPC server failed: %v", err)
			}
		}()
	} else {
		s.Logger.Debug("gRPC address not configured for notif_server; skipping gRPC listener: %v", err)
	}

	// 3. Start dual-mode auto-hello TCP Server (local plaintext tcp-hello + remote mTLS tls-hello on one port)
	sockCfg := socket_models.NewHybridSocketConfig("auto-hello", "server", "", socket_models.IsDockerRuntime())
	sockCfg.CertFile = localTLS.CertFile
	sockCfg.KeyFile = localTLS.KeyFile
	sockCfg.CAFile = localTLS.CAFile
	sockCfg.VerifyClient = localTLS.VerifyClient
	sockCfg.TLSMode = tlsMode

	sock, err := factory.CreateWithConfig("auto-hello:notif-server", tcpAddr, sockCfg, "server", true)
	if err != nil {
		return err
	}

	s.sockMu.Lock()
	select {
	case <-s.shutdown:
		s.sockMu.Unlock()
		_ = sock.Close()
		return nil
	default:
		s.serverSock = sock
		s.sockMu.Unlock()
	}
	defer sock.Close()

	s.Logger.Info("Notification Server TCP listening on %s", tcpAddr)

	for {
		conn, err := sock.Accept()
		if err != nil {
			select {
			case <-s.shutdown:
				return nil
			default:
				s.Logger.Error("Accept error: %v", err)
				continue
			}
		}

		s.sockMu.Lock()
		select {
		case <-s.shutdown:
			s.sockMu.Unlock()
			_ = conn.Close()
			return nil
		default:
			s.clients[conn] = struct{}{}
			s.connWg.Add(1)
			s.sockMu.Unlock()
		}

		go func(c socket_interfaces.TransportConnection) {
			defer func() {
				s.sockMu.Lock()
				delete(s.clients, c)
				s.sockMu.Unlock()
				s.connWg.Done()
			}()
			s.handleConnection(c)
		}(conn)
	}
}
