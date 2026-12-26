// The span files of programs that cannot send spans themselves. Another process reads them: the executor or the
// coordinator, as their directory says.
package obs

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// SpoolBytes bounds the file of one spool between two reads.
const SpoolBytes = 32 << 20

// SpoolCapDrops is the count of lines that found the file full, shared by every writer in the lock file.
func SpoolCapDrops(lock *os.File) (uint64, bool) {
	var raw [8]byte
	n, err := lock.ReadAt(raw[:], 0)
	if n == 0 && errors.Is(err, io.EOF) {
		return 0, true
	}
	return binary.LittleEndian.Uint64(raw[:]), err == nil
}

// Every line a writer of a spool loses is counted: one byte in SpoolLostFile, which every writer appends to without the
// lock, so the reader learns of the losses of other processes too. What the file does not take (a full disk) stays in
// the writer's memory. A line that found the spool full is counted apart, in the lock file.
const SpoolLostFile = "lost"

var spoolUncounted atomic.Uint64

// SpoolLost is the count of lost lines of dir: every writer's in the file, and this process's that the file did not take.
func SpoolLost(dir string) uint64 {
	n := spoolUncounted.Load()
	if st, err := os.Stat(filepath.Join(dir, SpoolLostFile)); err == nil {
		n += uint64(st.Size())
	}
	return n
}

// SpoolLine appends one span line to <dir>/current.jsonl. A lock it cannot get, a failed write or maxBytes of file loses
// it (help, never fail the work).
func SpoolLine(dir string, line []byte, maxBytes int64) {
	if dir == "" || spoolLine(dir, line, maxBytes) {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, SpoolLostFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		defer f.Close()
		_, err = f.Write([]byte{'\n'})
	}
	if err != nil {
		spoolUncounted.Add(1)
	}
}

// spoolLine: false when the line is neither kept nor counted.
func spoolLine(dir string, line []byte, maxBytes int64) bool {
	lock := LockSpool(dir)
	if lock == nil {
		return false
	}
	defer lock.Close()
	f, err := os.OpenFile(filepath.Join(dir, "current.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return false
	}
	if int64(len(line))+1 > maxBytes-stat.Size() {
		n, ok := SpoolCapDrops(lock)
		if !ok {
			return false
		}
		var raw [8]byte
		binary.LittleEndian.PutUint64(raw[:], n+1)
		_, err = lock.WriteAt(raw[:], 0)
		return err == nil
	}
	_, err = f.Write(append(line, '\n'))
	return err == nil
}

// Spool is a sink that appends to the spool in dir, which it makes.
func Spool(dir string) func(*Span) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("telemetry: span spool: %v", err)
	}
	return func(s *Span) {
		if b, err := json.Marshal(s); err == nil {
			SpoolLine(dir, b, SpoolBytes)
		}
	}
}

// Buffer keeps the newest spans in memory until another process takes them (a service with no directory the reader can
// open).
type Buffer struct {
	mu      sync.Mutex
	lines   []json.RawMessage
	dropped uint64
}

const bufferSpans = 5000

// Add is the sink.
func (b *Buffer) Add(s *Span) {
	line, err := json.Marshal(s)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lines) >= bufferSpans {
		b.lines = b.lines[1:]
		b.dropped++
	}
	b.lines = append(b.lines, line)
}

// Take empties the buffer and includes its loss reading without adding to the buffer.
func (b *Buffer) Take() []json.RawMessage {
	b.mu.Lock()
	out, dropped := b.lines, b.dropped
	b.lines = nil
	b.mu.Unlock()
	if len(out) == 0 && dropped == 0 {
		return nil
	}
	_, reading := Start(context.Background(), "telemetry.drops", KindCheck)
	reading.Start = reading.begin.UTC().Format(TimeFormat)
	reading.Set("fleet.span_dropped", strconv.FormatUint(dropped, 10))
	line, _ := json.Marshal(reading)
	return append(out, line)
}

// batchKeep: how long a written batch file stays for its reader, and how many at most.
const (
	batchKeep  = 24 * time.Hour
	batchFiles = 2000
)

// Batch collects the spans of one short run; Write puts them in one new file of dir, readable by everyone, and removes old
// ones. The reader cannot delete in a root directory, so the writer keeps the bound.
type Batch struct {
	dir string
	buf Buffer
}

// BatchFiles is the sink of a root job whose reader runs as another user.
func BatchFiles(dir string) *Batch { return &Batch{dir: dir} }

// Add is the sink.
func (b *Batch) Add(s *Span) { b.buf.Add(s) }

// Write stores the run's spans; a run without spans writes nothing.
func (b *Batch) Write() error {
	lines := b.buf.Take()
	if len(lines) == 0 {
		return nil
	}
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return err
	}
	var data []byte
	for _, l := range lines {
		data = append(append(data, l...), '\n')
	}
	name := filepath.Join(b.dir, strconv.FormatInt(time.Now().UnixNano(), 10)+"-"+strconv.Itoa(os.Getpid()))
	if err := os.WriteFile(name+".tmp", data, 0o644); err != nil {
		return err
	}
	if err := os.Chmod(name+".tmp", 0o644); err != nil { // the unit's umask would hide it from the reader
		return err
	}
	if err := os.Rename(name+".tmp", name+".jsonl"); err != nil {
		return err
	}
	if err := os.Chmod(b.dir, 0o755); err != nil {
		return err
	}
	old, err := filepath.Glob(filepath.Join(b.dir, "*.jsonl"))
	if err != nil {
		return err
	}
	slices.Sort(old)
	for i, f := range old {
		if info, err := os.Stat(f); err == nil && (i < len(old)-batchFiles || time.Since(info.ModTime()) > batchKeep) {
			os.Remove(f)
		}
	}
	return nil
}
