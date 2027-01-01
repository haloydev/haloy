package logging

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// LogEntry represents a structured log entry for streaming.
type LogEntry struct {
	Level                string         `json:"level"`
	Message              string         `json:"message"`
	Timestamp            time.Time      `json:"timestamp"`
	DeploymentID         string         `json:"deploymentID,omitempty"`
	AppName              string         `json:"appName,omitempty"`
	Domains              []string       `json:"domains,omitempty"`
	Fields               map[string]any `json:"fields,omitempty"`
	IsDeploymentComplete bool           `json:"isDeploymentComplete,omitempty"`
	IsDeploymentFailed   bool           `json:"isDeploymentFailed,omitempty"`
	IsDeploymentSuccess  bool           `json:"isDeploymentSuccess,omitempty"`
	IsHaloydInitComplete bool           `json:"isHaloydInitComplete,omitempty"`
}

type StreamPublisher interface {
	Publish(entry LogEntry)

	SubscribeGeneral() (<-chan LogEntry, string)
	UnsubscribeGeneral(subscriberID string)

	SubscribeDeployment(deploymentID string) <-chan LogEntry
	UnsubscribeDeployment(deploymentID string)

	Close()
}

// LogBroker manages general and per-deployment log streams.
type LogBroker struct {
	streams map[string]chan LogEntry // subscriberID -> channel
	buffer  []LogEntry

	deploymentStreams map[string]chan LogEntry // One channel per deployment ID
	deploymentBuffer  map[string][]LogEntry

	maxBuffer        int
	subscriberIDSeed int
	mutex            sync.RWMutex
	closed           bool
}

func NewLogBroker() StreamPublisher {
	return &LogBroker{
		streams:           make(map[string]chan LogEntry),
		buffer:            make([]LogEntry, 0),
		deploymentStreams: make(map[string]chan LogEntry),
		deploymentBuffer:  make(map[string][]LogEntry),
		maxBuffer:         100,
		subscriberIDSeed:  1,
	}
}

// Publish drops slow subscribers when their channels fill.
func (lb *LogBroker) Publish(entry LogEntry) {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()

	if lb.closed {
		return
	}

	lb.buffer = append(lb.buffer, entry)
	if len(lb.buffer) > lb.maxBuffer {
		lb.buffer = lb.buffer[len(lb.buffer)-lb.maxBuffer:]
	}

	for subscriberID, ch := range lb.streams {
		select {
		case ch <- entry:
		default:
			close(ch)
			delete(lb.streams, subscriberID)
		}
	}

	if entry.DeploymentID != "" {
		lb.publishToDeployment(entry.DeploymentID, entry)
	}
}

func (lb *LogBroker) publishToDeployment(deploymentID string, entry LogEntry) {
	buffer := lb.deploymentBuffer[deploymentID]
	buffer = append(buffer, entry)
	if len(buffer) > lb.maxBuffer {
		buffer = buffer[len(buffer)-lb.maxBuffer:]
	}
	lb.deploymentBuffer[deploymentID] = buffer

	if ch, exists := lb.deploymentStreams[deploymentID]; exists {
		select {
		case ch <- entry:
		default:
			close(ch)
			delete(lb.deploymentStreams, deploymentID)
			delete(lb.deploymentBuffer, deploymentID)
		}
	}
}

// SubscribeGeneral returns a stream of all logs and its subscription ID.
func (lb *LogBroker) SubscribeGeneral() (<-chan LogEntry, string) {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()

	if lb.closed {
		ch := make(chan LogEntry)
		close(ch)
		return ch, ""
	}

	subscriberID := lb.generateSubscriberID()

	ch := make(chan LogEntry, 100)

	var bufferCopy []LogEntry
	if len(lb.buffer) > 0 {
		bufferCopy = make([]LogEntry, len(lb.buffer))
		copy(bufferCopy, lb.buffer)
	}

	lb.streams[subscriberID] = ch

	if len(bufferCopy) > 0 {
		go func() {
			for _, entry := range bufferCopy {
				select {
				case ch <- entry:
				case <-time.After(2 * time.Second):
					lb.mutex.Lock()
					if existingCh, exists := lb.streams[subscriberID]; exists && existingCh == ch {
						close(ch)
						delete(lb.streams, subscriberID)
					}
					lb.mutex.Unlock()
					return
				}
			}
		}()
	}

	return ch, subscriberID
}

func (lb *LogBroker) UnsubscribeGeneral(subscriberID string) {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()

	if ch, exists := lb.streams[subscriberID]; exists {
		close(ch)
		delete(lb.streams, subscriberID)
	}
}

// SubscribeDeployment returns the shared channel for a deployment.
func (lb *LogBroker) SubscribeDeployment(deploymentID string) <-chan LogEntry {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()

	if lb.closed {
		ch := make(chan LogEntry)
		close(ch)
		return ch
	}

	if existingCh, exists := lb.deploymentStreams[deploymentID]; exists {
		return existingCh
	}

	// Replaying under the lock preserves order and avoids racing with
	// unsubscription. The channel fits the backlog plus a burst of live events.
	buffer := lb.deploymentBuffer[deploymentID]
	ch := make(chan LogEntry, len(buffer)+lb.maxBuffer)
	for _, entry := range buffer {
		ch <- entry
	}
	lb.deploymentStreams[deploymentID] = ch

	return ch
}

func (lb *LogBroker) UnsubscribeDeployment(deploymentID string) {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()

	if ch, exists := lb.deploymentStreams[deploymentID]; exists {
		close(ch)
		delete(lb.deploymentStreams, deploymentID)
	}
	delete(lb.deploymentBuffer, deploymentID)
}

// Close shuts down the broker and closes all subscriber channels.
func (lb *LogBroker) Close() {
	lb.mutex.Lock()
	defer lb.mutex.Unlock()

	if lb.closed {
		return
	}

	lb.closed = true

	for subscriberID, ch := range lb.streams {
		close(ch)
		delete(lb.streams, subscriberID)
	}

	for deploymentID, ch := range lb.deploymentStreams {
		close(ch)
		delete(lb.deploymentStreams, deploymentID)
	}

	lb.buffer = nil
	lb.deploymentBuffer = nil
}

func (lb *LogBroker) generateSubscriberID() string {
	id := lb.subscriberIDSeed
	lb.subscriberIDSeed++
	return fmt.Sprintf("general_%d", id)
}

// StreamHandler is a slog.Handler that publishes log records to a StreamPublisher.
type StreamHandler struct {
	publisher       StreamPublisher
	level           slog.Leveler
	persistentAttrs []slog.Attr
}

// NewStreamHandler creates a new streaming handler at the given minimum level.
func NewStreamHandler(publisher StreamPublisher, level slog.Leveler) slog.Handler {
	return &StreamHandler{
		publisher: publisher,
		level:     level,
	}
}

func (sh *StreamHandler) Handle(ctx context.Context, rec slog.Record) error {
	var deploymentID, appName string
	var isDeploymentComplete, isDeploymentFailed, isDeploymentSuccess, isHaloydInitComplete bool
	var domains []string
	fields := make(map[string]any)

	for _, attr := range sh.persistentAttrs {
		switch attr.Key {
		case AttrDeploymentID:
			deploymentID = attr.Value.String()
		case AttrDeploymentComplete:
			isDeploymentComplete = attr.Value.Bool()
		case AttrDeploymentFailed:
			isDeploymentFailed = attr.Value.Bool()
		case AttrDeploymentSuccess:
			isDeploymentSuccess = attr.Value.Bool()
		case AttrHaloydInitComplete:
			isHaloydInitComplete = attr.Value.Bool()
		case AttrAppName, AttrApp:
			appName = attr.Value.String()
		case AttrDomains:
			if arr, ok := attr.Value.Any().([]string); ok {
				domains = arr
			}
		case AttrError:
			if err, ok := attr.Value.Any().(error); ok && err != nil {
				fields[attr.Key] = err.Error()
			} else {
				fields[attr.Key] = attr.Value.String()
			}
		default:
			fields[attr.Key] = attr.Value.String()
		}
	}

	// Record attributes override persistent ones.
	rec.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case AttrDeploymentID:
			deploymentID = a.Value.String()
		case AttrDeploymentComplete:
			isDeploymentComplete = a.Value.Bool()
		case AttrDeploymentFailed:
			isDeploymentFailed = a.Value.Bool()
		case AttrDeploymentSuccess:
			isDeploymentSuccess = a.Value.Bool()
		case AttrHaloydInitComplete:
			isHaloydInitComplete = a.Value.Bool()
		case AttrAppName, AttrApp:
			appName = a.Value.String()
		case AttrDomains:
			if arr, ok := a.Value.Any().([]string); ok {
				domains = arr
			}
		case AttrError:
			if err, ok := a.Value.Any().(error); ok {
				fields[a.Key] = err.Error()
			} else {
				fields[a.Key] = a.Value.String()
			}
		default:
			fields[a.Key] = a.Value.String()
		}
		return true
	})

	entry := LogEntry{
		Level:                rec.Level.String(),
		Message:              rec.Message,
		Timestamp:            rec.Time,
		DeploymentID:         deploymentID,
		AppName:              appName,
		Domains:              domains,
		Fields:               fields,
		IsDeploymentComplete: isDeploymentComplete,
		IsDeploymentFailed:   isDeploymentFailed,
		IsDeploymentSuccess:  isDeploymentSuccess,
		IsHaloydInitComplete: isHaloydInitComplete,
	}

	if sh.publisher != nil {
		sh.publisher.Publish(entry)
	}

	return nil
}

func (sh *StreamHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	newAttrs := make([]slog.Attr, len(sh.persistentAttrs)+len(attrs))
	copy(newAttrs, sh.persistentAttrs)
	copy(newAttrs[len(sh.persistentAttrs):], attrs)

	return &StreamHandler{
		publisher:       sh.publisher,
		level:           sh.level,
		persistentAttrs: newAttrs,
	}
}

// Enabled reports whether the handler handles records at the given level.
func (sh *StreamHandler) Enabled(_ context.Context, level slog.Level) bool {
	minLevel := slog.LevelInfo
	if sh.level != nil {
		minLevel = sh.level.Level()
	}
	return level >= minLevel
}

func (sh *StreamHandler) WithGroup(_ string) slog.Handler {
	return &StreamHandler{
		publisher:       sh.publisher,
		level:           sh.level,
		persistentAttrs: sh.persistentAttrs,
	}
}
