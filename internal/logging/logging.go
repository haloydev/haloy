package logging

import (
	"io"
	"log/slog"
	"os"
)

const (
	AttrDeploymentID       = "deploymentID"
	AttrDeploymentComplete = "deploymentComplete"
	AttrDeploymentFailed   = "deploymentFailed"
	AttrDeploymentSuccess  = "deploymentSuccess"

	AttrHaloydInitComplete = "haloydInitComplete"

	AttrAppName = "appName"
	AttrApp     = "app"
	AttrDomains = "domains"

	AttrError = "error"
)

// NewLogger creates a text logger with optional streaming.
func NewLogger(level slog.Level, publisher StreamPublisher) *slog.Logger {
	return newLoggerWithWriter(os.Stdout, level, publisher)
}

func newLoggerWithWriter(w io.Writer, level slog.Level, publisher StreamPublisher) *slog.Logger {
	baseHandler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	if publisher != nil {
		return slog.New(slog.NewMultiHandler(baseHandler, NewStreamHandler(publisher, level)))
	}
	return slog.New(baseHandler)
}

// NewDeploymentLogger attaches a nonempty deployment ID to every entry.
func NewDeploymentLogger(deploymentID string, level slog.Level, publisher StreamPublisher) *slog.Logger {
	logger := NewLogger(level, publisher)
	if deploymentID != "" {
		return logger.With("deploymentID", deploymentID)
	}
	return logger
}

// LogFatal logs an error and exits with status 1.
func LogFatal(logger *slog.Logger, message string, args ...any) {
	logger.Error(message, args...)
	os.Exit(1)
}

// LogDeploymentComplete signals success to CLI clients and ends the deployment stream.
func LogDeploymentComplete(logger *slog.Logger, domains []string, deploymentID, appName, message string) {
	logger.Info(
		message,
		AttrApp, appName,
		AttrDeploymentID, deploymentID,
		AttrDomains, domains,
		AttrDeploymentComplete, true,
		AttrDeploymentSuccess, true,
	)
}

// LogDeploymentFailed signals failure to CLI clients and ends the deployment stream.
func LogDeploymentFailed(logger *slog.Logger, deploymentID, appName, message string, err error) {
	logger.Error(
		message,
		AttrApp, appName,
		AttrDeploymentID, deploymentID,
		AttrError, err,
		AttrDeploymentComplete, true,
		AttrDeploymentFailed, true,
	)
}
