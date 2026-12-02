package state

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Event struct {
	Sequence uint64          `json:"sequence"`
	At       time.Time       `json:"at"`
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
	Previous string          `json:"previous"`
	Checksum string          `json:"checksum"`
}
type eventCore struct {
	Sequence uint64          `json:"sequence"`
	At       time.Time       `json:"at"`
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
	Previous string          `json:"previous"`
}
type Journal struct {
	path       string
	file       *os.File
	mu         sync.Mutex
	sequence   uint64
	checksum   string
	Clock      func() time.Time
	BeforeSync func(Event) error
}

func OpenJournal(path string) (*Journal, []Event, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, nil, err
	}
	events, validBytes, err := readEvents(path)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if info.Size() != validBytes {
		if err := f.Truncate(validBytes); err != nil {
			f.Close()
			return nil, nil, err
		}
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return nil, nil, err
	}
	j := &Journal{path: path, file: f}
	if len(events) > 0 {
		last := events[len(events)-1]
		j.sequence = last.Sequence
		j.checksum = last.Checksum
	}
	return j, events, nil
}

func (j *Journal) Append(kind string, payload any) (Event, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return Event{}, errors.New("journal closed")
	}
	if strings.TrimSpace(kind) == "" {
		return Event{}, errors.New("event type required")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Event{}, err
	}
	at := time.Now().UTC()
	if j.Clock != nil {
		at = j.Clock().UTC()
	}
	core := eventCore{Sequence: j.sequence + 1, At: at, Type: kind, Payload: raw, Previous: j.checksum}
	sum, err := checksumCore(core)
	if err != nil {
		return Event{}, err
	}
	event := Event{Sequence: core.Sequence, At: at, Type: kind, Payload: raw, Previous: j.checksum, Checksum: sum}
	if j.BeforeSync != nil {
		if err := j.BeforeSync(event); err != nil {
			return Event{}, err
		}
	}
	line, err := json.Marshal(event)
	if err != nil {
		return Event{}, err
	}
	line = append(line, '\n')
	// Always append at the current end: another process sharing the journal
	// may have grown the file through its own descriptor since this handle
	// was last positioned. Without this seek the write would overwrite the
	// tail of a concurrent writer's event.
	if _, err := j.file.Seek(0, io.SeekEnd); err != nil {
		return Event{}, err
	}
	if _, err := j.file.Write(line); err != nil {
		return Event{}, err
	}
	if err := j.file.Sync(); err != nil {
		return Event{}, err
	}
	j.sequence = event.Sequence
	j.checksum = event.Checksum
	return event, nil
}
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	j.file = nil
	return err
}
func (j *Journal) Sequence() uint64 { j.mu.Lock(); defer j.mu.Unlock(); return j.sequence }

func readEvents(path string) ([]Event, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	events := []Event{}
	var offset int64
	previous := ""
	sequence := uint64(0)
	for {
		line, readErr := r.ReadBytes('\n')
		if len(line) > 0 {
			if line[len(line)-1] != '\n' {
				if readErr == io.EOF {
					return events, offset, nil
				}
				return nil, 0, readErr
			}
			var event Event
			if err := json.Unmarshal(bytes.TrimSpace(line), &event); err != nil {
				return nil, 0, fmt.Errorf("journal offset %d: %w", offset, err)
			}
			if event.Sequence != sequence+1 {
				return nil, 0, fmt.Errorf("journal sequence %d follows %d", event.Sequence, sequence)
			}
			if event.Previous != previous {
				return nil, 0, fmt.Errorf("journal event %d previous checksum mismatch", event.Sequence)
			}
			core := eventCore{Sequence: event.Sequence, At: event.At, Type: event.Type, Payload: event.Payload, Previous: event.Previous}
			want, err := checksumCore(core)
			if err != nil {
				return nil, 0, err
			}
			if event.Checksum != want {
				return nil, 0, fmt.Errorf("journal event %d checksum mismatch", event.Sequence)
			}
			events = append(events, event)
			previous = event.Checksum
			sequence = event.Sequence
			offset += int64(len(line))
		}
		if readErr == io.EOF {
			return events, offset, nil
		}
		if readErr != nil {
			return nil, 0, readErr
		}
	}
}
func checksumCore(c eventCore) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func ParseSequence(checksum string) (uint64, error) {
	parts := strings.SplitN(checksum, ":", 2)
	if len(parts) != 2 {
		return 0, errors.New("bad sequence token")
	}
	return strconv.ParseUint(parts[0], 10, 64)
}
