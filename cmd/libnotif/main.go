package main

// =============================================================================
// ESSENTIAL PROCESS:
// CGO shared library bridge exporting C ABI functions for dispatching direct,
// multi-channel notifications to notif-server over gRPC (Port 1027).
// Failure Policy: Fail-Fast on empty target address; evict broken gRPC channels
// on transport failure and record thread-local C error diagnostics.
//
// DATA FLOW:
// Polyglot Caller (C++, VBA, Python, Rust) -> C ABI -> NotifService.SendNotification -> notif-server
//
// KEY PARAMETERS:
// - targetAddr: Host:port string of notif-server gRPC listener (canonical: 1027).
// - level: Alert severity level (TRADE, CRITICAL, WARNING, REPORT, INFO).
// - message: Notification body content.
// - attachment: Optional path or URI to attached asset.
// - tagsCSV: Comma-separated destination routing tags (e.g. "telegram,discord").
// - timeoutSec: RPC timeout in seconds.
// =============================================================================

/*
#include <stdlib.h>
#include <string.h>

#if defined(_MSC_VER)
    #define THREAD_LOCAL __declspec(thread)
#else
    #define THREAD_LOCAL _Thread_local
#endif

static THREAD_LOCAL char last_error_buf[1024] = {0};

static void set_c_last_error(const char* err) {
    if (err == NULL) {
        last_error_buf[0] = '\0';
        return;
    }
    strncpy(last_error_buf, err, sizeof(last_error_buf) - 1);
    last_error_buf[sizeof(last_error_buf) - 1] = '\0';
}

static const char* get_c_last_error() {
    return last_error_buf;
}
*/
import "C"

import (
	"context"
	"strings"
	"sync"
	"time"
	"unsafe"

	pb "github.com/Bastien-Antigravity/notif-server/src/schemas/protobuf"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// -----------------------------------------------------------------------------

var (
	connMu  sync.Mutex
	conns   = make(map[string]*grpc.ClientConn)
	clients = make(map[string]pb.NotifServiceClient)
)

// -----------------------------------------------------------------------------

func setLastError(err string) {
	if err == "" {
		C.set_c_last_error(nil)
		return
	}
	cStr := C.CString(err)
	defer C.free(unsafe.Pointer(cStr))
	C.set_c_last_error(cStr)
}

// -----------------------------------------------------------------------------

func getOrInitClient(targetAddr string) (pb.NotifServiceClient, error) {
	connMu.Lock()
	defer connMu.Unlock()

	if client, ok := clients[targetAddr]; ok {
		return client, nil
	}

	conn, err := grpc.NewClient(
		targetAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, err
	}

	conns[targetAddr] = conn
	client := pb.NewNotifServiceClient(conn)
	clients[targetAddr] = client
	return client, nil
}

// -----------------------------------------------------------------------------

func evictClient(targetAddr string) {
	connMu.Lock()
	defer connMu.Unlock()

	if conn, ok := conns[targetAddr]; ok && conn != nil {
		_ = conn.Close()
	}
	delete(conns, targetAddr)
	delete(clients, targetAddr)
}

// -----------------------------------------------------------------------------

//export Notif_Send
func Notif_Send(targetAddr, level, message, attachment, tagsCSV *C.char) C.int {
	return Notif_SendWithTimeout(targetAddr, level, message, attachment, tagsCSV, 5.0)
}

// -----------------------------------------------------------------------------

//export Notif_SendWithTimeout
func Notif_SendWithTimeout(targetAddr, level, message, attachment, tagsCSV *C.char, timeoutSec C.double) C.int {
	target := strings.TrimSpace(C.GoString(targetAddr))
	if target == "" {
		setLastError("targetAddr cannot be empty")
		return 1
	}

	client, err := getOrInitClient(target)
	if err != nil {
		setLastError("failed to connect to " + target + ": " + err.Error())
		return 2
	}

	sec := float64(timeoutSec)
	if sec <= 0 {
		sec = 5.0
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(sec*float64(time.Second)))
	defer cancel()

	var tags []string
	if tagsCSV != nil {
		rawTags := C.GoString(tagsCSV)
		if rawTags != "" {
			for _, t := range strings.Split(rawTags, ",") {
				t = strings.TrimSpace(t)
				if t != "" {
					tags = append(tags, t)
				}
			}
		}
	}

	req := &pb.NotifRequest{
		Level:      C.GoString(level),
		Message:    C.GoString(message),
		Attachment: C.GoString(attachment),
		Tags:       tags,
	}

	resp, err := client.SendNotification(ctx, req)
	if err != nil {
		evictClient(target)
		setLastError("rpc SendNotification failed: " + err.Error())
		return 3
	}

	if !resp.Success {
		setLastError("notification server rejected message")
		return 4
	}

	setLastError("")
	return 0
}

// -----------------------------------------------------------------------------

//export Notif_GetLastError
func Notif_GetLastError() *C.char {
	cErr := C.get_c_last_error()
	if cErr == nil || *cErr == 0 {
		return nil
	}
	return C.CString(C.GoString(cErr))
}

// -----------------------------------------------------------------------------

//export Notif_FreeString
func Notif_FreeString(ptr *C.char) {
	if ptr != nil {
		C.free(unsafe.Pointer(ptr))
	}
}

// -----------------------------------------------------------------------------

//export Notif_Close
func Notif_Close() {
	connMu.Lock()
	defer connMu.Unlock()
	for addr, conn := range conns {
		if conn != nil {
			_ = conn.Close()
		}
		delete(conns, addr)
		delete(clients, addr)
	}
	setLastError("")
}

// -----------------------------------------------------------------------------

func main() {}
