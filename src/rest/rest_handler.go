package rest

// =============================================================================
// ESSENTIAL PROCESS:
// Provides HTTP REST endpoints and hosts OpenMFE web component assets for notif-server.
// Allows external clients and web-interface to inspect notifiers, send test notifications,
// and dynamically reconfigure alerting providers.
// Failure Policy: Bounded 1 MB request bodies, strict HTTP method validation, and
// bounded HTTP server read/write/idle timeouts.
//
// DATA FLOW:
// 1. Incoming HTTP requests are matched against registered REST routes.
// 2. Payloads are size-bounded via http.MaxBytesReader and delegated to ControlServiceImpl.
// 3. Responses are serialized as JSON and returned with CORS headers.
//
// KEY PARAMETERS:
// - logger: Unified logger instance.
// - control: ControlServiceImpl instance wrapping NotifController.
// - server: HTTP server reference for graceful shutdown.
// =============================================================================

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Bastien-Antigravity/notif-server/src/grpc_control"
	notif_interfaces "github.com/Bastien-Antigravity/notif-server/src/interfaces"

	toolbox_config "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/config"
	unilog_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
)

//go:embed mfe.js
var mfeJS string

const maxRESTBodyBytes = 1 << 20 // 1 MB maximum JSON body payload

// -----------------------------------------------------------------------------
// RESTHandler handles HTTP management requests
// -----------------------------------------------------------------------------

// RESTHandler exposes HTTP REST management endpoints and embedded OpenMFE assets.
type RESTHandler struct {
	logger     unilog_interfaces.Logger
	controller notif_interfaces.NotifController
	control    *grpc_control.ControlServiceImpl
	appConfig  *toolbox_config.AppConfig
	server     *http.Server
	mu         sync.Mutex
}

// -----------------------------------------------------------------------------

// NewRESTHandler creates a new RESTHandler instance.
func NewRESTHandler(controller notif_interfaces.NotifController, logger unilog_interfaces.Logger) *RESTHandler {
	return &RESTHandler{
		logger:     logger,
		controller: controller,
		control:    grpc_control.NewControlService(controller, logger),
	}
}

// -----------------------------------------------------------------------------

// SetAppConfig attaches the ecosystem AppConfig for live endpoint resolution in /api/v1/contracts.
func (h *RESTHandler) SetAppConfig(cfg *toolbox_config.AppConfig) {
	h.appConfig = cfg
}

// -----------------------------------------------------------------------------

// RegisterRoutes registers the REST routes to the provided mux.
func (h *RESTHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/notifiers/list", h.handleListNotifiers)
	mux.HandleFunc("/api/v1/notif/test", h.handleSendTest)
	mux.HandleFunc("/api/v1/config/reload", h.handleReloadConfig)
	mux.HandleFunc("/api/v1/status", h.handleStatus)
	mux.HandleFunc("/api/v1/contracts", h.handleContracts)
	mux.HandleFunc("/api/v1/config/alerting/get", h.handleGetAlertingConfig)
	mux.HandleFunc("/api/v1/config/alerting/set", h.handleSetAlertingConfig)
	mux.HandleFunc("/api/v1/config/alerting/add", h.handleAddProvider)
	mux.HandleFunc("/api/v1/config/alerting/remove", h.handleRemoveProvider)
	mux.HandleFunc("/api/v1/config/alerting/types", h.handleGetSupportedTypes)

	// Serve embedded static files (OpenMFE Web Component bundles)
	mfeHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write([]byte(mfeJS))
	}
	mux.HandleFunc("/static/js/mfe-loader.js", mfeHandler)
	mux.HandleFunc("/static/mfe.js", mfeHandler)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleListNotifiers(w http.ResponseWriter, r *http.Request) {
	resp, _ := h.control.ListNotifiers(r.Context(), &grpc_control.ListNotifiersRequest{})
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleSendTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRESTBodyBytes)
	var req struct {
		Level   string `json:"level"`
		Title   string `json:"title"`
		Message string `json:"message"`
		Tag     string `json:"tag"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(req.Tag) != "" && h.controller != nil {
		if err := h.controller.SendTestNotificationToTag(req.Tag, req.Level, req.Title, req.Message); err != nil {
			h.sendJSON(w, &grpc_control.ControlResponse{
				Success:   false,
				Message:   fmt.Sprintf("Failed to send targeted test notification: %v", err),
				Timestamp: time.Now().Unix(),
				ErrorCode: "SEND_FAILED",
			})
			return
		}
		h.sendJSON(w, &grpc_control.ControlResponse{
			Success:   true,
			Message:   fmt.Sprintf("Test notification queued exclusively for '%s'", req.Tag),
			Timestamp: time.Now().Unix(),
		})
		return
	}

	resp, _ := h.control.SendTestNotification(r.Context(), &grpc_control.SendTestNotificationRequest{
		Level:   req.Level,
		Title:   req.Title,
		Message: req.Message,
	})
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleReloadConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp, _ := h.control.ReloadConfig(r.Context(), &grpc_control.ReloadConfigRequest{})
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleStatus(w http.ResponseWriter, r *http.Request) {
	resp, _ := h.control.GetStatus(r.Context(), &grpc_control.GetStatusRequest{})
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleGetAlertingConfig(w http.ResponseWriter, r *http.Request) {
	resp, _ := h.control.GetAlertingConfig(r.Context(), &grpc_control.GetAlertingConfigRequest{})
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleSetAlertingConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRESTBodyBytes)
	var req grpc_control.SetAlertingConfigRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	resp, _ := h.control.SetAlertingConfig(r.Context(), &req)
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleAddProvider(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRESTBodyBytes)
	var req grpc_control.AddProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	resp, _ := h.control.AddProvider(r.Context(), &req)
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleRemoveProvider(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRESTBodyBytes)
	var req grpc_control.RemoveProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	resp, _ := h.control.RemoveProvider(r.Context(), &req)
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) handleGetSupportedTypes(w http.ResponseWriter, r *http.Request) {
	resp, _ := h.control.GetSupportedTypes(r.Context(), &grpc_control.GetSupportedTypesRequest{})
	h.sendJSON(w, resp)
}

// -----------------------------------------------------------------------------

func (h *RESTHandler) sendJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

// -----------------------------------------------------------------------------

// Handler returns the REST API handler with route registration and CORS wrapping.
func (h *RESTHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// -----------------------------------------------------------------------------

// StartServer starts an HTTP server for the REST API on the specified address.
func (h *RESTHandler) StartServer(addr string) error {
	if !strings.Contains(addr, ":") {
		addr = ":" + addr
	}
	h.logger.Info("Starting REST management server on %s", addr)

	h.mu.Lock()
	h.server = &http.Server{
		Addr:              addr,
		Handler:           h.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	server := h.server
	h.mu.Unlock()

	err := server.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// -----------------------------------------------------------------------------

// StartServerPort is a convenience helper that accepts an integer port.
func (h *RESTHandler) StartServerPort(port int) error {
	return h.StartServer(fmt.Sprintf(":%d", port))
}

// -----------------------------------------------------------------------------

// Stop gracefully shuts down the HTTP server.
func (h *RESTHandler) Stop(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.server != nil {
		h.logger.Info("Stopping REST management server...")
		return h.server.Shutdown(ctx)
	}
	return nil
}
