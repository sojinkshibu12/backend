package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
)

func newLogger(output io.Writer, format, level string) (*slog.Logger, error) {
	var minimum slog.Level
	if err := minimum.UnmarshalText([]byte(strings.ToUpper(strings.TrimSpace(level)))); err != nil {
		return nil, fmt.Errorf("LOG_LEVEL must be a slog level such as debug, info, warn, or error")
	}
	options := &slog.HandlerOptions{Level: minimum}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		return slog.New(slog.NewJSONHandler(output, options)), nil
	case "text":
		return slog.New(slog.NewTextHandler(output, options)), nil
	default:
		return nil, fmt.Errorf("LOG_FORMAT must be json or text")
	}
}
