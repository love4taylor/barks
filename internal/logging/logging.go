package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const componentKey = "component"

type storedAttr struct {
	groups []string
	attr   slog.Attr
}

type humanHandler struct {
	output io.Writer
	mu     *sync.Mutex
	attrs  []storedAttr
	groups []string
}

func New(output io.Writer) *slog.Logger {
	return slog.New(&humanHandler{
		output: output,
		mu:     &sync.Mutex{},
	})
}

func (h *humanHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (h *humanHandler) Handle(_ context.Context, record slog.Record) error {
	component := ""
	details := make([]string, 0, len(h.attrs)+record.NumAttrs())
	for _, stored := range h.attrs {
		appendAttr(&component, &details, stored.groups, stored.attr)
	}
	record.Attrs(func(attr slog.Attr) bool {
		appendAttr(&component, &details, h.groups, attr)
		return true
	})

	var line strings.Builder
	line.WriteString(record.Time.Format("2006-01-02 15:04:05"))
	line.WriteByte(' ')
	_, _ = fmt.Fprintf(&line, "%-5s", record.Level.String())
	if component != "" {
		line.WriteString(" [")
		line.WriteString(oneLine(component))
		line.WriteByte(']')
	}
	line.WriteByte(' ')
	line.WriteString(oneLine(record.Message))
	if len(details) > 0 {
		line.WriteString(" | ")
		line.WriteString(strings.Join(details, ", "))
	}
	line.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.output, line.String())
	return err
}

func (h *humanHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := h.clone()
	for _, attr := range attrs {
		clone.attrs = append(clone.attrs, storedAttr{
			groups: append([]string(nil), h.groups...),
			attr:   attr,
		})
	}
	return clone
}

func (h *humanHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := h.clone()
	clone.groups = append(clone.groups, name)
	return clone
}

func (h *humanHandler) clone() *humanHandler {
	return &humanHandler{
		output: h.output,
		mu:     h.mu,
		attrs:  append([]storedAttr(nil), h.attrs...),
		groups: append([]string(nil), h.groups...),
	}
}

func appendAttr(component *string, details *[]string, groups []string, attr slog.Attr) {
	value := attr.Value.Resolve()
	if attr.Key == "" && value.Kind() != slog.KindGroup {
		return
	}
	if value.Kind() == slog.KindGroup {
		if attr.Key != "" {
			groups = append(append([]string(nil), groups...), attr.Key)
		}
		for _, child := range value.Group() {
			appendAttr(component, details, groups, child)
		}
		return
	}
	if len(groups) == 0 && attr.Key == componentKey {
		*component = value.String()
		return
	}

	key := strings.Join(append(append([]string(nil), groups...), attr.Key), ".")
	*details = append(*details, key+": "+formatValue(value))
}

func formatValue(value slog.Value) string {
	switch value.Kind() {
	case slog.KindString:
		return oneLine(value.String())
	case slog.KindTime:
		return value.Time().Format(time.RFC3339)
	case slog.KindDuration:
		return value.Duration().String()
	case slog.KindAny:
		if err, ok := value.Any().(error); ok {
			return oneLine(err.Error())
		}
		return oneLine(fmt.Sprint(value.Any()))
	default:
		return value.String()
	}
}

func oneLine(value string) string {
	return strings.NewReplacer(
		"\n", `\n`,
		"\r", `\r`,
		"\t", `\t`,
	).Replace(value)
}

func Configure(output io.Writer) {
	slog.SetDefault(New(output))
}

func For(component string) *slog.Logger {
	return slog.Default().With(componentKey, component)
}

func Info(component, message string, args ...any) {
	For(component).Info(message, args...)
}

func Warn(component, message string, args ...any) {
	For(component).Warn(message, args...)
}

func Error(component, message string, args ...any) {
	For(component).Error(message, args...)
}
