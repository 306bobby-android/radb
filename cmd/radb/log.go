package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

// newLogger builds the logger everything reports through. radb's log is read by
// a person watching a terminal, so it is laid out for that: the time, what
// happened, then the particulars.
//
//	14:02:11  adb device connected  serial=0A021FDD4005CG state=device
//	14:02:40  warning: refused host:kill  peer=127.0.0.1:49064
func newLogger(verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(&lineHandler{
		mu:    &sync.Mutex{},
		w:     os.Stderr,
		level: level,
		color: wantColor(os.Stderr),
	})
}

// newLoggerTo is newLogger for somewhere other than the terminal.
func newLoggerTo(w io.Writer, verbose bool) *slog.Logger {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	return slog.New(&lineHandler{mu: &sync.Mutex{}, w: w, level: level})
}

// wantColor is true for a terminal that has not asked to be left plain.
func wantColor(f *os.File) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// lineHandler writes one readable line per record.
type lineHandler struct {
	mu    *sync.Mutex
	w     io.Writer
	level slog.Level
	color bool
	attrs string // attributes bound with With, already rendered
}

func (h *lineHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *lineHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	var b strings.Builder
	b.WriteString(h.attrs)
	for _, a := range attrs {
		writeAttr(&b, a)
	}
	c.attrs = b.String()
	return &c
}

// WithGroup is not used anywhere in radb, and flat keys read better on a
// terminal than qualified ones would.
func (h *lineHandler) WithGroup(string) slog.Handler { return h }

const (
	dim    = "\x1b[2m"
	yellow = "\x1b[33m"
	red    = "\x1b[31m"
	reset  = "\x1b[0m"
)

func (h *lineHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	paint := func(code, s string) {
		if h.color && code != "" {
			b.WriteString(code + s + reset)
		} else {
			b.WriteString(s)
		}
	}

	paint(dim, r.Time.Format("15:04:05"))
	b.WriteString("  ")
	switch {
	case r.Level >= slog.LevelError:
		paint(red, "error: "+r.Message)
	case r.Level >= slog.LevelWarn:
		paint(yellow, "warning: "+r.Message)
	case r.Level < slog.LevelInfo:
		paint(dim, "debug: "+r.Message)
	default:
		b.WriteString(r.Message)
	}

	var attrs strings.Builder
	attrs.WriteString(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&attrs, a)
		return true
	})
	if attrs.Len() > 0 {
		b.WriteString(" ")
		paint(dim, attrs.String())
	}
	b.WriteString("\n")

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

// writeAttr renders " key=value", quoting a value only when it would otherwise
// be ambiguous to read.
func writeAttr(b *strings.Builder, a slog.Attr) {
	v := a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	s := v.String()
	if v.Kind() == slog.KindAny {
		s = fmt.Sprint(v.Any())
	}
	if s == "" || strings.ContainsAny(s, " \t\n\"=") {
		s = strconv.Quote(s)
	}
	b.WriteString(" " + a.Key + "=" + s)
}
