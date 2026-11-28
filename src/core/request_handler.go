package notifier

// =============================================================================
// ESSENTIAL PROCESS:
// Handles serialization and deserialization of notification messages using Cap'n Proto.
// Provides a high-performance binary encoding for cross-process communication.
// Failure Policy: Fail-Fast on malformed frames with explicit error return.
//
// DATA FLOW:
// 1. Sources call NotifNcapSerialize to convert Go structs to packed Cap'n Proto bytes.
// 2. Sinks call DeserializeNotifMsg to reconstruct Go structs from packed binary frames.
//
// KEY PARAMETERS:
// - notifMessage: The structured universal-logger NotifMessage payload.
// - data: Packed Cap'n Proto NotifierMsg wire bytes.
// =============================================================================

import (
	"fmt"

	capnp_notifier "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/schemas/notifier"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"

	capnplib "capnproto.org/go/capnp/v3"
)

// -----------------------------------------------------------------------------

// NotifNcapHandler provides Cap'n Proto serialization helpers for notification frames.
type NotifNcapHandler struct {
	Name string
}

// -----------------------------------------------------------------------------

// NewNotifHandler creates a new NotifNcapHandler instance.
func NewNotifHandler(name string) *NotifNcapHandler {
	return &NotifNcapHandler{Name: name}
}

// -----------------------------------------------------------------------------

// NotifNcapSerialize serializes a NotifMessage into packed Cap'n Proto binary format.
// Allocates a fresh message arena per call and skips empty fields/lists to minimize allocations.
func (notifNcapHandler *NotifNcapHandler) NotifNcapSerialize(notifMessage *utils.NotifMessage) []byte {
	if notifMessage == nil {
		return nil
	}

	capnplibMsg, memSeg, err := capnplib.NewMessage(capnplib.SingleSegment(nil))
	if err != nil {
		return nil
	}

	notifObj, err := capnp_notifier.NewRootNotifierMsg(memSeg)
	if err != nil {
		return nil
	}

	if notifMessage.Message != "" {
		_ = notifObj.SetMessage_(notifMessage.Message)
	}
	if notifMessage.Attachment != "" {
		_ = notifObj.SetAttachment(notifMessage.Attachment)
	}
	if notifMessage.Level != "" {
		_ = notifObj.SetLevel(notifMessage.Level)
	}

	if len(notifMessage.Tags) > 0 {
		tList, err := notifObj.NewTags(int32(len(notifMessage.Tags)))
		if err == nil {
			for i, val := range notifMessage.Tags {
				_ = tList.Set(i, val)
			}
		}
	}

	byteMsg, err := capnplibMsg.MarshalPacked()
	if err != nil {
		return nil
	}
	return byteMsg
}

// -----------------------------------------------------------------------------

// DeserializeNotifMsg parses a packed Cap'n Proto byte slice into a NotifMessage.
// Checks Cap'n Proto pointer presence before decoding text/list fields to avoid
// unnecessary heap allocations on empty optional fields.
func DeserializeNotifMsg(data []byte) (*utils.NotifMessage, error) {
	capnpMessage, err := capnplib.UnmarshalPacked(data)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal packed message: %w", err)
	}
	goObj, err := capnp_notifier.ReadRootNotifierMsg(capnpMessage)
	if err != nil {
		return nil, fmt.Errorf("failed to read root message: %w", err)
	}

	notifMessage := &utils.NotifMessage{}

	if goObj.HasMessage_() {
		if val, err := goObj.Message_(); err == nil {
			notifMessage.Message = val
		}
	}
	if goObj.HasAttachment() {
		if val, err := goObj.Attachment(); err == nil {
			notifMessage.Attachment = val
		}
	}
	if goObj.HasLevel() {
		if val, err := goObj.Level(); err == nil {
			notifMessage.Level = val
		}
	}

	if goObj.HasTags() {
		if tagList, err := goObj.Tags(); err == nil {
			n := tagList.Len()
			if n > 0 {
				tags := make([]string, n)
				for i := 0; i < n; i++ {
					val, _ := tagList.At(i)
					tags[i] = val
				}
				notifMessage.Tags = tags
			}
		}
	}

	return notifMessage, nil
}

// -----------------------------------------------------------------------------

// NotifNcapDeSerialize parses a packed Cap'n Proto byte slice, returning nil on error.
func (notifNcapHandler *NotifNcapHandler) NotifNcapDeSerialize(data []byte) *utils.NotifMessage {
	msg, _ := DeserializeNotifMsg(data)
	return msg
}
