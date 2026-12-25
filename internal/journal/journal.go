// Package journal is an append-only log of records in numbered segment files.
//
// A segment begins with eight bytes that name the format. Then follow frames:
//
//	length  uint32  of the payload
//	crc     uint32  CRC-32C of everything else in the frame and of its position
//	synced  uint64  how much of this file was known to be on disk when the frame was written
//	payload
//
// All numbers are little endian. The position is part of the checksum, so that
// a frame is valid only where it was written.
package journal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	magic  = "SWYDLOG1"
	header = 16
	// MaxRecord limits one payload.
	MaxRecord = 16 << 20
)

var table = crc32.MakeTable(crc32.Castagnoli)

// ErrDamaged means that data which was safely on disk is no longer there.
var ErrDamaged = errors.New("journal: damaged")

type Options struct {
	MaxSegment int64         // a new file begins when one gets larger
	SyncEvery  time.Duration // how often to flush to disk. 0 flushes after every record
}

// Pos is the place of a record.
type Pos struct {
	Segment uint32
	Offset  int64
}

// Journal may be used from any goroutine.
type Journal struct {
	dir  string
	opts Options
	lock *os.File

	mu      sync.Mutex
	file    *os.File
	segment uint32
	first   uint32 // the oldest segment that still exists
	size    int64
	synced  int64
	broken  error // set when the state of the disk is unknown

	flush sync.Mutex // held while the file is flushed or changed for the next
	stop  chan struct{}
	done  chan struct{}
}

// Report tells what Open found.
type Report struct {
	Records  int
	Segments int
	Cut      int64 // bytes at the end that did not form a record
}

// Open reads all records in their order and makes the journal ready for more.
//
// A crash can leave a frame at the end that is not complete. It is cut off. If
// something is wrong in front of a point that was known to be on disk, Open
// returns ErrDamaged and changes nothing.
func Open(dir string, opts Options, each func(Pos, []byte) error) (*Journal, Report, error) {
	var rep Report
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, rep, err
	}
	lock, err := lockDir(dir)
	if err != nil {
		return nil, rep, err
	}
	j := &Journal{dir: dir, opts: opts, lock: lock, stop: make(chan struct{}), done: make(chan struct{})}
	if err := j.recover(&rep, each); err != nil {
		lock.Close()
		return nil, rep, err
	}
	go j.flusher()
	return j, rep, nil
}

func (j *Journal) path(segment uint32) string {
	return filepath.Join(j.dir, fmt.Sprintf("%08d.log", segment))
}

func (j *Journal) recover(rep *Report, each func(Pos, []byte) error) error {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return err
	}
	var segments []uint32
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".log"); ok {
			n, err := strconv.ParseUint(name, 10, 32)
			if err != nil || n == 0 {
				return fmt.Errorf("journal: unexpected file %s", e.Name())
			}
			segments = append(segments, uint32(n))
		}
	}
	slices.Sort(segments)
	rep.Segments = len(segments)
	if len(segments) == 0 {
		j.first = 1
		return j.create(1)
	}
	j.first = segments[0]
	for i, n := range segments {
		if n != j.first+uint32(i) {
			return fmt.Errorf("%w: segment %d is missing", ErrDamaged, j.first+uint32(i))
		}
	}
	for i, n := range segments {
		b, err := os.ReadFile(j.path(n))
		if err != nil {
			return err
		}
		last := i == len(segments)-1
		if last && len(b) < len(magic) && strings.HasPrefix(magic, string(b)) {
			// The crash came right after the file was made.
			rep.Cut += int64(len(b))
			if err := os.Remove(j.path(n)); err != nil {
				return err
			}
			return j.create(n)
		}
		if !strings.HasPrefix(string(b), magic) {
			return fmt.Errorf("%w: %s does not begin like a journal", ErrDamaged, j.path(n))
		}
		at := int64(len(magic))
		for at < int64(len(b)) {
			payload, _, ok := frame(b, at, n)
			if !ok {
				break
			}
			if err := each(Pos{n, at}, payload); err != nil {
				return fmt.Errorf("%s at %d: %w", j.path(n), at, err)
			}
			rep.Records++
			at += header + int64(len(payload))
		}
		if at == int64(len(b)) && !last {
			continue
		}
		if !last {
			// A file is flushed before the next one begins.
			return fmt.Errorf("%w: %s at byte %d", ErrDamaged, j.path(n), at)
		}
		if later := confirmed(b, at, n); later > at {
			return fmt.Errorf("%w: %s at byte %d, although the disk had confirmed everything up to %d", ErrDamaged, j.path(n), at, later)
		}
		f, err := os.OpenFile(j.path(n), os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		rep.Cut += int64(len(b)) - at
		if at < int64(len(b)) {
			err = f.Truncate(at)
		}
		if err == nil {
			err = f.Sync()
		}
		if err == nil {
			_, err = f.Seek(at, io.SeekStart)
		}
		if err != nil {
			f.Close()
			return err
		}
		j.file, j.segment, j.size, j.synced = f, n, at, at
	}
	return nil
}

func checksum(b []byte, segment uint32, at int64) uint32 {
	var pos [12]byte
	binary.LittleEndian.PutUint32(pos[:], segment)
	binary.LittleEndian.PutUint64(pos[4:], uint64(at))
	sum := crc32.Update(0, table, pos[:])
	sum = crc32.Update(sum, table, b[:4])
	return crc32.Update(sum, table, b[8:])
}

// frame returns the payload of the frame at a position, if there is a valid one.
func frame(b []byte, at int64, segment uint32) (payload []byte, synced int64, ok bool) {
	rest := b[at:]
	if len(rest) < header {
		return nil, 0, false
	}
	n := int64(binary.LittleEndian.Uint32(rest))
	if n > MaxRecord || int64(len(rest)) < header+n {
		return nil, 0, false
	}
	rest = rest[:header+n]
	if checksum(rest, segment, at) != binary.LittleEndian.Uint32(rest[4:]) {
		return nil, 0, false
	}
	return rest[header:], int64(binary.LittleEndian.Uint64(rest[8:])), true
}

// confirmed looks for valid frames behind a broken one, and returns the highest
// position that one of them says was on disk. Without such a frame, or if they
// say nothing about the broken part, it was still on its way when the power failed.
func confirmed(b []byte, at int64, segment uint32) int64 {
	var highest int64
	for p := at + 1; p+header <= int64(len(b)); p++ {
		if payload, synced, ok := frame(b, p, segment); ok {
			highest = max(highest, synced)
			p += header + int64(len(payload)) - 1
		}
	}
	return highest
}

// create begins a new segment. The caller holds both locks or is alone.
func (j *Journal) create(segment uint32) error {
	f, err := os.OpenFile(j.path(segment), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(magic); err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = syncDir(j.dir)
	}
	if err != nil {
		f.Close()
		return err
	}
	j.file, j.segment = f, segment
	j.size, j.synced = int64(len(magic)), int64(len(magic))
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Append writes a record. When it returns, the record survives a crash of this
// process. It survives a power failure after the next flush.
func (j *Journal) Append(payload []byte) (Pos, error) {
	if len(payload) > MaxRecord {
		return Pos{}, fmt.Errorf("journal: record of %d bytes", len(payload))
	}
	j.mu.Lock()
	full := j.size >= j.opts.MaxSegment
	j.mu.Unlock()
	if full {
		if err := j.rotate(); err != nil {
			return Pos{}, err
		}
	}
	pos, err := j.append(payload)
	if err == nil && j.opts.SyncEvery == 0 {
		err = j.Sync()
	}
	return pos, err
}

func (j *Journal) append(payload []byte) (Pos, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.broken != nil {
		return Pos{}, j.broken
	}
	b := make([]byte, header, header+len(payload))
	binary.LittleEndian.PutUint32(b, uint32(len(payload)))
	binary.LittleEndian.PutUint64(b[8:], uint64(j.synced))
	b = append(b, payload...)
	binary.LittleEndian.PutUint32(b[4:], checksum(b, j.segment, j.size))
	if _, err := j.file.Write(b); err != nil {
		// Part of the frame may be there, for example on a full disk. Take it back,
		// so that the next record does not stand behind a broken one.
		if undo := j.file.Truncate(j.size); undo != nil {
			j.broken = fmt.Errorf("journal: %w, and then: %w", err, undo)
		} else if _, undo := j.file.Seek(j.size, io.SeekStart); undo != nil {
			j.broken = undo
		}
		return Pos{}, err
	}
	pos := Pos{j.segment, j.size}
	j.size += int64(len(b))
	return pos, nil
}

func (j *Journal) rotate() error {
	j.flush.Lock()
	defer j.flush.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.broken != nil {
		return j.broken
	}
	if j.size < j.opts.MaxSegment {
		return nil // Somebody else was faster.
	}
	old := j.file
	if err := old.Sync(); err != nil {
		j.broken = err
		return err
	}
	j.synced = j.size
	if err := j.create(j.segment + 1); err != nil {
		// The old file is intact and stays in use.
		os.Remove(j.path(j.segment + 1))
		return err
	}
	return old.Close()
}

// Sync flushes all records to disk.
func (j *Journal) Sync() error {
	j.flush.Lock()
	defer j.flush.Unlock()
	j.mu.Lock()
	f, size, broken := j.file, j.size, j.broken
	clean := j.synced == size
	j.mu.Unlock()
	if broken != nil || clean {
		return broken
	}
	err := f.Sync()
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil {
		// The system may have dropped the data, and a second attempt would report
		// success without having written it. Only a restart shows what is there.
		j.broken = fmt.Errorf("journal: flush failed: %w", err)
		return j.broken
	}
	j.synced = size
	return nil
}

func (j *Journal) flusher() {
	defer close(j.done)
	if j.opts.SyncEvery == 0 {
		return
	}
	tick := time.NewTicker(j.opts.SyncEvery)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			j.Sync() // A failure is kept and returned by the next Append.
		case <-j.stop:
			return
		}
	}
}

// Err returns the error that made the journal stop accepting records.
func (j *Journal) Err() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.broken
}

// Read returns the record at a position that Append or Open named.
func (j *Journal) Read(p Pos) ([]byte, error) {
	f, err := os.Open(j.path(p.Segment))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, header)
	if _, err := f.ReadAt(head, p.Offset); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(head)
	if n > MaxRecord {
		return nil, ErrDamaged
	}
	b := make([]byte, header+int(n))
	if _, err := f.ReadAt(b, p.Offset); err != nil {
		return nil, err
	}
	if checksum(b, p.Segment, p.Offset) != binary.LittleEndian.Uint32(b[4:]) {
		return nil, ErrDamaged
	}
	return b[header:], nil
}

// RemoveBefore deletes whole segments with a lower number.
func (j *Journal) RemoveBefore(segment uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	for ; j.first < min(segment, j.segment); j.first++ {
		if err := os.Remove(j.path(j.first)); err != nil {
			return err
		}
	}
	return nil
}

// Segment returns the number of the file that is being written.
func (j *Journal) Segment() uint32 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.segment
}

// Close flushes and closes the journal.
func (j *Journal) Close() error {
	close(j.stop)
	<-j.done
	err := j.Sync()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.broken == nil {
		j.broken = os.ErrClosed
	}
	return errors.Join(err, j.file.Close(), j.lock.Close())
}
