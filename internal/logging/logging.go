package logging

import (
	"io"
	"log/slog"
	"time"
)

func New(output io.Writer) *slog.Logger {
	handler := slog.NewTextHandler(output, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, attribute slog.Attr) slog.Attr {
			if len(groups) == 0 && attribute.Key == slog.TimeKey {
				return slog.String(slog.TimeKey, attribute.Value.Time().Format(time.RFC3339))
			}
			return attribute
		},
	})
	return slog.New(handler)
}

func Configure(output io.Writer) {
	slog.SetDefault(New(output))
}

func For(source string) *slog.Logger {
	return slog.Default().With("source", source)
}

func Info(source, message string, args ...any) {
	For(source).Info(message, args...)
}

func Warn(source, message string, args ...any) {
	For(source).Warn(message, args...)
}

func Error(source, message string, args ...any) {
	For(source).Error(message, args...)
}
