package core

// =============================================================================
// ESSENTIAL PROCESS:
// Manages asynchronous ingestion (Notify / SendRaw), tag/level/default routing,
// isolated sequential per-provider worker queues, and fallback alert dispatch.
// Failure Policy: Tracked Drop-Newest + WARNING on queue saturation; bounded
// dispatch timeout per attempt with sequential fallback to DefaultTag on error.
//
// DATA FLOW:
// 1. Notify / SendRaw push NotifMessage structs into NotifChan.
// 2. processMessage drains NotifChan and routes via dispatchMessage.
// 3. Per-provider sequential workers invoke NotifSender.SendMessage and update metrics.
//
// KEY PARAMETERS:
// - dispatchTimeout: Per-attempt delivery budget (default 30s).
// - senderQueues: Buffered 100-message per-provider worker channels.
// =============================================================================

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Bastien-Antigravity/notif-server/src/interfaces"
	"github.com/Bastien-Antigravity/notif-server/src/models"

	toolbox_wiretap "github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/wiretap"
	log_interfaces "github.com/Bastien-Antigravity/universal-logger/src/interfaces"
	"github.com/Bastien-Antigravity/universal-logger/src/utils"
)

// -----------------------------------------------------------------------------

// Notify sends a structured notification message.
func (notifier *Notifier) Notify(msg *utils.NotifMessage) error {
	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	if notifier.isStopping {
		return errors.New("notifier is shutting down; rejecting new notifications")
	}

	select {
	case notifier.NotifChan <- msg:
		return nil
	default:
		notifier.droppedIngestion.Add(1)
		return context.DeadlineExceeded
	}
}

// -----------------------------------------------------------------------------

// SendRaw deserializes a binary Cap'n Proto notification frame and queues it.
func (notifier *Notifier) SendRaw(data []byte) error {
	msg, err := DeserializeNotifMsg(data)
	if err != nil {
		notifier.Logger.Error("SendRaw: error deserializing message: %v", err)
		return err
	}
	return notifier.Notify(msg)
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) startSenderWorkerLocked(tag string, sender interfaces.NotifSender, prevDone chan struct{}) {
	if isNilSender(sender) {
		return
	}
	if tag == "" {
		tag = sender.GetTag()
	}
	queue := make(chan *utils.NotifMessage, 100)
	notifier.senderQueues[tag] = queue

	metrics := &models.SenderMetrics{}
	notifier.senderMetrics[tag] = metrics

	currentDone := make(chan struct{})
	notifier.workerDone[tag] = currentDone

	notifier.workersWg.Add(1)
	go func() {
		defer notifier.workersWg.Done()
		defer close(currentDone)

		if prevDone != nil {
			<-prevDone
		}

		notifier.startSenderWorker(tag, sender, queue, metrics)
	}()
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) startSenderWorker(tag string, sender interfaces.NotifSender, queue chan *utils.NotifMessage, metrics *models.SenderMetrics) {
	if isNilSender(sender) {
		return
	}
	if tag == "" {
		tag = sender.GetTag()
	}
	notifier.mu.RLock()
	timeout := notifier.dispatchTimeout
	notifier.mu.RUnlock()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	for msg := range queue {
		isFallbackMsg := msg.Level == "FALLBACK"
		attemptTimeout := timeout
		sourceName := notifier.Name
		if isFallbackMsg {
			attemptTimeout = 20 * time.Second
			sourceName = "fallback"
		}

		ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
		err := sender.SendMessage(ctx, msg.Message, msg.Attachment, sourceName)
		cancel()

		if err != nil {
			if metrics != nil {
				metrics.RecordFailure(err)
			}
			if isFallbackMsg {
				notifier.Logger.Error("[%s] Fallback alert delivery failed: %v", tag, err)
				continue
			}
			notifier.Logger.Error("[%s] Dispatch failed: %v", tag, err)
			notifier.enqueueFallbackAlert(tag, msg, err)
		} else {
			if metrics != nil {
				metrics.RecordSuccess()
			}
			if toolbox_wiretap.IsEnabled() {
				toolbox_wiretap.RecordEvent(
					"notif_server",
					tag,
					"HTTP",
					"ProviderDispatch",
					"SendMessage",
					"external",
					"outbound",
					msg.Level,
					len(msg.Message),
					0,
					false,
					true,
				)
			}
		}
	}
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) enqueueFallbackAlert(failedTag string, origMsg *utils.NotifMessage, cause error) {
	notifier.mu.RLock()
	defaultSender := notifier.DefaultSender
	defaultTag := notifier.DefaultTag
	defaultQueue := notifier.senderQueues[defaultTag]
	defaultMetrics := notifier.senderMetrics[defaultTag]
	stopping := notifier.isStopping
	notifier.mu.RUnlock()

	if defaultSender == nil || failedTag == defaultTag || origMsg.Level == "FALLBACK" {
		return
	}

	fallbackText := fmt.Sprintf("⚠️ [Notification Fallback] Provider '%s' failed to deliver alert: %v\nOriginal message: %s", failedTag, cause, origMsg.Message)
	fbMsg := &utils.NotifMessage{
		Message:    fallbackText,
		Attachment: origMsg.Attachment,
		Level:      "FALLBACK",
		Tags:       []string{defaultTag},
	}

	if defaultQueue != nil && !stopping {
		select {
		case defaultQueue <- fbMsg:
			notifier.Logger.Info("Queued fallback alert to %s for failed provider '%s'", defaultTag, failedTag)
			return
		default:
			if defaultMetrics != nil {
				defaultMetrics.RecordDrop()
			}
			notifier.Logger.Warning("[%s] Default fallback queue (%s) full! Dropping fallback alert.", failedTag, defaultTag)
			return
		}
	}

	fbCtx, fbCancel := context.WithTimeout(context.Background(), 20*time.Second)
	fbErr := defaultSender.SendMessage(fbCtx, fallbackText, origMsg.Attachment, "fallback")
	fbCancel()
	if fbErr != nil {
		if defaultMetrics != nil {
			defaultMetrics.RecordFailure(fbErr)
		}
		notifier.Logger.Error("[%s] Fallback alert delivery to %s failed: %v", failedTag, defaultTag, fbErr)
	} else {
		if defaultMetrics != nil {
			defaultMetrics.RecordSuccess()
		}
		notifier.Logger.Info("Dispatched fallback alert to %s for failed provider '%s'", defaultTag, failedTag)
	}
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) processMessage() {
	defer notifier.processWg.Done()
	for {
		select {
		case recvNotifMessage := <-notifier.NotifChan:
			if recvNotifMessage != nil {
				notifier.dispatchMessage(recvNotifMessage, false)
			}
		case <-notifier.shutdown:
			for {
				select {
				case recvNotifMessage := <-notifier.NotifChan:
					if recvNotifMessage != nil {
						notifier.dispatchMessage(recvNotifMessage, true)
					}
				default:
					return
				}
			}
		}
	}
}

// -----------------------------------------------------------------------------

func addUniqueTag(tags []string, candidate string) []string {
	for _, existing := range tags {
		if existing == candidate {
			return tags
		}
	}
	return append(tags, candidate)
}

func hasBracketTagPrefix(msg, tag string) bool {
	n := len(tag)
	return len(msg) >= n+2 && msg[0] == '[' && msg[n+1] == ']' && msg[1:1+n] == tag
}

// -----------------------------------------------------------------------------

func (notifier *Notifier) dispatchMessage(recvNotifMessage *utils.NotifMessage, draining bool) {
	if strings.Contains(recvNotifMessage.Message, "Notification dropped:") || strings.Contains(recvNotifMessage.Message, "No worker queue found") {
		return
	}

	msgToSend := recvNotifMessage

	notifier.mu.RLock()
	defer notifier.mu.RUnlock()

	debugEnabled := notifier.Logger != nil && notifier.Logger.GetLevel() == log_interfaces.LevelDebug

	var tagBuf [8]string
	targetTags := tagBuf[:0]

	for _, tag := range msgToSend.Tags {
		if _, ok := notifier.TagToSenderMap[tag]; ok {
			targetTags = addUniqueTag(targetTags, tag)
		}
	}

	if msgToSend.Level != "" {
		tags, ok := notifier.levelToTags[msgToSend.Level]
		if !ok {
			tags, ok = notifier.levelToTags[strings.ToUpper(msgToSend.Level)]
		}
		if ok {
			if debugEnabled {
				notifier.Logger.Debug("Level-based implicit routing: %s -> %v", msgToSend.Level, tags)
			}
			for _, tag := range tags {
				if _, ok := notifier.TagToSenderMap[tag]; ok {
					targetTags = addUniqueTag(targetTags, tag)
				}
			}
		}
	}

	if len(targetTags) == 0 {
		if notifier.DefaultTag != "" {
			notifier.Logger.Info("No specific provider match for message (level: '%s', tags: %v); routing to default provider '%s'", msgToSend.Level, msgToSend.Tags, notifier.DefaultTag)
			targetTags = append(targetTags, notifier.DefaultTag)

			reason := "Untagged Alert"
			if len(msgToSend.Tags) > 0 {
				reason = fmt.Sprintf("Unmapped Tags: %v", msgToSend.Tags)
			} else if msgToSend.Level != "" {
				reason = fmt.Sprintf("Unmapped Level: %s", msgToSend.Level)
			}
			if !strings.HasPrefix(msgToSend.Message, "⚠️ [Default Fallback") {
				msgCopy := *msgToSend
				msgCopy.Message = fmt.Sprintf("⚠️ [Default Fallback - %s]\n%s", reason, msgCopy.Message)
				msgToSend = &msgCopy
			}
		} else {
			notifier.Logger.Warning("Notification dropped: no active default sender configured to receive alert: %s", msgToSend.Message)
		}
	}

	filteredTags := targetTags[:0]
	for _, tag := range targetTags {
		if !hasBracketTagPrefix(msgToSend.Message, tag) {
			filteredTags = append(filteredTags, tag)
		}
	}
	targetTags = filteredTags

	if debugEnabled {
		notifier.Logger.Debug("Processing message with final tags: %s", strings.Join(targetTags, ","))
	}

	for _, tag := range targetTags {
		if queue, ok := notifier.senderQueues[tag]; ok {
			if draining {
				select {
				case queue <- msgToSend:
				case <-time.After(2 * time.Second):
					if m, ok := notifier.senderMetrics[tag]; ok {
						m.RecordDrop()
					}
					notifier.Logger.Warning("[%s] Worker queue saturated during shutdown drain! Dropping notification.", tag)
				}
			} else {
				select {
				case queue <- msgToSend:
				default:
					if m, ok := notifier.senderMetrics[tag]; ok {
						m.RecordDrop()
					}
					notifier.Logger.Warning("[%s] Worker queue full! Dropping notification to prevent OOM.", tag)
				}
			}
		} else {
			notifier.Logger.Warning("No worker queue found for tag: %s", tag)
		}
	}
}
