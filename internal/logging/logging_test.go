package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestNewLoggerMultiHandlerFanOutAndLevelFiltering(t *testing.T) {
	broker := NewLogBroker()
	defer broker.Close()

	ch, subID := broker.SubscribeGeneral()
	defer broker.UnsubscribeGeneral(subID)

	var buf bytes.Buffer
	logger := newLoggerWithWriter(&buf, slog.LevelInfo, broker)

	// Debug record should be filtered out by both handlers.
	logger.Debug("ignored debug")

	// Info record should reach both the text writer and the broker.
	logger.With(AttrDeploymentID, "dep-123", AttrAppName, "web").
		WithGroup("deploy").
		Info("deploying container", AttrError, errors.New("boom"), "step", "pull")

	output := buf.String()
	if strings.Contains(output, "ignored debug") {
		t.Fatalf("text output unexpectedly contained debug log: %q", output)
	}
	if !strings.Contains(output, "deploying container") || !strings.Contains(output, "deploymentID=dep-123") {
		t.Fatalf("text output missing expected fields: %q", output)
	}

	select {
	case entry := <-ch:
		if entry.Message != "deploying container" {
			t.Fatalf("entry.Message = %q, want %q", entry.Message, "deploying container")
		}
		if entry.DeploymentID != "dep-123" {
			t.Fatalf("entry.DeploymentID = %q, want %q", entry.DeploymentID, "dep-123")
		}
		if entry.AppName != "web" {
			t.Fatalf("entry.AppName = %q, want %q", entry.AppName, "web")
		}
		if entry.Fields[AttrError] != "boom" || entry.Fields["step"] != "pull" {
			t.Fatalf("entry.Fields = %#v, want error=boom and step=pull", entry.Fields)
		}
	default:
		t.Fatal("expected published log entry in broker subscriber channel")
	}
}
