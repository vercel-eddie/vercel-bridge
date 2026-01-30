package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

const (
	defaultLogFile = "/var/log/devconfeat.log"
)

// Logger is the global slog logger instance
var Logger *slog.Logger

// InitLogging initializes the slog logger based on environment configuration.
//
// Environment variable LOG_OUTPUT controls where logs go:
//   - "file" (default): logs to /var/log/devconfeat.log (or LOG_FILE if set)
//   - "stdout": logs to stdout only
//   - "stderr": logs to stderr only
//   - "stdout,stderr": logs to both stdout and stderr
//   - "file,stdout": logs to file and stdout
//   - "file,stderr": logs to file and stderr
//   - "all": logs to file, stdout, and stderr
//
// Environment variable LOG_FILE overrides the default log file path.
// Environment variable LOG_LEVEL sets the log level (debug, info, warn, error). Default: info
func InitLogging() error {
	logOutput := os.Getenv("LOG_OUTPUT")
	if logOutput == "" {
		logOutput = "file"
	}

	logFile := os.Getenv("LOG_FILE")
	if logFile == "" {
		logFile = defaultLogFile
	}

	logLevel := os.Getenv("LOG_LEVEL")
	if logLevel == "" {
		logLevel = "info"
	}

	// Parse log level
	var level slog.Level
	switch strings.ToLower(logLevel) {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	// Build list of writers based on LOG_OUTPUT
	var writers []io.Writer
	outputs := strings.Split(strings.ToLower(logOutput), ",")

	for _, output := range outputs {
		output = strings.TrimSpace(output)
		switch output {
		case "stdout":
			writers = append(writers, os.Stdout)
		case "stderr":
			writers = append(writers, os.Stderr)
		case "file":
			// Ensure log directory exists
			logDir := filepath.Dir(logFile)
			if err := os.MkdirAll(logDir, 0755); err != nil {
				// Fall back to /tmp if we can't create the log directory
				logFile = "/tmp/devconfeat.log"
			}

			f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				// If we can't open the log file, fall back to stderr
				writers = append(writers, os.Stderr)
			} else {
				writers = append(writers, f)
			}
		case "all":
			writers = append(writers, os.Stdout, os.Stderr)
			// Also add file
			logDir := filepath.Dir(logFile)
			if err := os.MkdirAll(logDir, 0755); err != nil {
				logFile = "/tmp/devconfeat.log"
			}
			f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err == nil {
				writers = append(writers, f)
			}
		}
	}

	// Default to stderr if no writers configured
	if len(writers) == 0 {
		writers = append(writers, os.Stderr)
	}

	// Create multi-writer if needed
	var writer io.Writer
	if len(writers) == 1 {
		writer = writers[0]
	} else {
		writer = io.MultiWriter(writers...)
	}

	// Create handler with options
	opts := &slog.HandlerOptions{
		Level: level,
	}

	handler := slog.NewTextHandler(writer, opts)
	Logger = slog.New(handler)

	// Set as default logger
	slog.SetDefault(Logger)

	return nil
}
