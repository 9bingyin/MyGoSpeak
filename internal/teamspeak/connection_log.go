package teamspeak

import (
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/honeybbq/teamspeak-go/stream"
)

type connectionLog struct {
	mu         sync.Mutex
	generation uint64
	entries    []LogEntry
	nextID     uint64
	changed    func()
	level      slog.LevelVar
}
type logLineWriter struct {
	emit func(string)
}

func (w logLineWriter) Write(p []byte) (int, error) {
	for line := range strings.SplitSeq(strings.TrimRight(string(p), "\r\n"), "\n") {
		if line != "" {
			w.emit(line)
		}
	}
	return len(p), nil
}

func (s *connectionLog) logger(gen uint64) *slog.Logger {
	handler := slog.NewTextHandler(logLineWriter{
		emit: func(line string) {
			s.append(gen, line)
		},
	}, &slog.HandlerOptions{
		Level: &s.level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				return slog.String(slog.TimeKey, a.Value.Time().Format("15:04:05.000"))
			}
			return a
		},
	})
	return slog.New(handler)
}

// The SDK may hold its client lock when writing; only take the log lock here.
func (s *connectionLog) reset(gen uint64) {
	s.mu.Lock()
	s.generation = gen
	s.entries = nil
	s.mu.Unlock()
}

// Entries are append-only; trimming allocates a new backing array.
func (s *connectionLog) history() []LogEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clip(s.entries)
}

func (s *connectionLog) setCallback(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = fn
}

func (s *connectionLog) append(gen uint64, line string) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation == gen {
		s.nextID++
		s.entries = appendHistory(s.entries, LogEntry{ID: s.nextID, Line: line}, 500)
		return s.changed
	}
	return nil
}

func (s *Session) appendStreamLog(gen, connection uint64, message string) {
	line := "time=" + time.Now().Format("15:04:05.000") + " level=DEBUG [live] " + message
	s.mu.Lock()
	if s.generation != gen || s.client == nil || s.client.Session() != connection || s.streams == nil || s.reconnecting {
		s.mu.Unlock()
		return
	}
	changed := s.logs.append(gen, line)
	s.mu.Unlock()
	if changed != nil {
		changed()
	}
}

func (s *Session) Streams(gen, connection uint64) (*stream.Streams, func(string), error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if gen != s.generation || s.client == nil || s.client.Session() != connection || s.streams == nil || !s.streams.Supported() || s.reconnecting {
		return nil, nil, ErrStaleSession
	}
	return s.streams, func(message string) { s.appendStreamLog(gen, connection, message) }, nil
}

// ConnectionLogs returns the current read-only history without building a server snapshot.
func (s *Session) ConnectionLogs() []LogEntry     { return s.logs.history() }
func (s *Session) SetStreamLogCallback(fn func()) { s.logs.setCallback(fn) }
