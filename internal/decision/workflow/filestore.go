package workflow

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// FileStore is a MemStore that also appends every event to a JSON-lines file
// (fsync per append). On open it replays the file and verifies each tenant's
// hash chain, refusing to start on corruption.
type FileStore struct {
	*MemStore
	f *os.File
}

// OpenFileStore opens or creates path with 0600 permissions.
func OpenFileStore(path string) (*FileStore, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	m := NewMemStore()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			f.Close()
			return nil, fmt.Errorf("decision ledger file: %w", err)
		}
		m.seq++
		e.Seq = m.seq
		m.events[e.TenantID] = append(m.events[e.TenantID], e)
	}
	if err := sc.Err(); err != nil {
		f.Close()
		return nil, err
	}
	for _, evs := range m.events {
		if err := Verify(evs); err != nil {
			f.Close()
			return nil, err
		}
	}
	return &FileStore{MemStore: m, f: f}, nil
}

// Append implements Store, persisting before acknowledging.
func (s *FileStore) Append(e Event) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.appendLocked(e)
	b, err := json.Marshal(out)
	if err == nil {
		_, err = s.f.Write(append(b, '\n'))
	}
	if err == nil {
		err = s.f.Sync()
	}
	if err != nil {
		// roll back the in-memory append so memory never leads disk
		list := s.events[out.TenantID]
		s.events[out.TenantID] = list[:len(list)-1]
		s.seq--
		return Event{}, err
	}
	return out, nil
}

// Close closes the underlying file.
func (s *FileStore) Close() error { return s.f.Close() }
