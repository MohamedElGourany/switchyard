// Package cache keeps answers to requests that were sent before, byte for byte.
//
// Every team has its own cache with its own limit. A team can neither read what
// another one asked nor push it out.
package cache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
)

// Key identifies a request.
type Key [32]byte

// KeyOf hashes the parts one after the other, each with its length, so that
// moving a byte from one part to the next makes another key.
func KeyOf(parts ...[]byte) Key {
	h := sha256.New()
	var n [8]byte
	for _, p := range parts {
		binary.LittleEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	return Key(h.Sum(nil))
}

// Entry is a stored answer, as it was sent to the client.
type Entry struct {
	ContentType string
	Body        []byte
	Usage       chat.Usage
	Model       string
}

// Limits of one team.
type Limits struct {
	TTL      time.Duration
	MaxBytes int64
}

type Cache struct {
	mu    sync.Mutex
	teams map[string]*shelf
}

type shelf struct {
	items   map[Key]*list.Element
	order   *list.List // the most recently used first
	bytes   int64
	flights map[Key]*flight
}

type item struct {
	key     Key
	entry   *Entry
	size    int64
	expires time.Time
}

type flight struct {
	done  chan struct{}
	entry *Entry // nil if there is nothing to share
}

func New() *Cache { return &Cache{teams: map[string]*shelf{}} }

// Lead is the duty to fetch an answer that others may be waiting for.
type Lead struct {
	c      *Cache
	team   string
	key    Key
	limits Limits
	f      *flight
	once   sync.Once
}

// Get returns a stored answer. If there is none, the first caller gets the lead
// and has to end it with Finish. Callers that ask for the same meanwhile wait
// for that answer; if it cannot be shared, one of them gets the lead.
func (c *Cache) Get(ctx context.Context, team string, key Key, limits Limits) (e *Entry, waited bool, lead *Lead, err error) {
	for {
		c.mu.Lock()
		s := c.teams[team]
		if s == nil {
			s = &shelf{items: map[Key]*list.Element{}, order: list.New(), flights: map[Key]*flight{}}
			c.teams[team] = s
		}
		if el := s.items[key]; el != nil {
			it := el.Value.(*item)
			if time.Now().Before(it.expires) {
				s.order.MoveToFront(el)
				c.mu.Unlock()
				return it.entry, waited, nil, nil
			}
			s.remove(el)
		}
		f := s.flights[key]
		if f == nil {
			f = &flight{done: make(chan struct{})}
			s.flights[key] = f
			c.mu.Unlock()
			return nil, waited, &Lead{c: c, team: team, key: key, limits: limits, f: f}, nil
		}
		c.mu.Unlock()
		waited = true
		select {
		case <-f.done:
			if f.entry != nil {
				return f.entry, true, nil, nil
			}
		case <-ctx.Done():
			return nil, true, nil, context.Cause(ctx)
		}
	}
}

// Finish stores the answer and gives it to those who wait. With nil, nothing is
// stored. Only the first call counts.
func (l *Lead) Finish(e *Entry) {
	l.once.Do(func() {
		l.c.mu.Lock()
		defer l.c.mu.Unlock()
		s := l.c.teams[l.team]
		delete(s.flights, l.key)
		if e != nil {
			s.put(l.key, e, l.limits)
		}
		l.f.entry = e
		close(l.f.done)
	})
}

func (s *shelf) put(key Key, e *Entry, limits Limits) {
	const overhead = 256
	size := int64(len(e.Body)) + overhead
	if size > limits.MaxBytes {
		return
	}
	if old := s.items[key]; old != nil {
		s.remove(old)
	}
	s.items[key] = s.order.PushFront(&item{key, e, size, time.Now().Add(limits.TTL)})
	s.bytes += size
	for s.bytes > limits.MaxBytes {
		s.remove(s.order.Back())
	}
}

func (s *shelf) remove(el *list.Element) {
	it := s.order.Remove(el).(*item)
	delete(s.items, it.key)
	s.bytes -= it.size
}

// Size returns the number of stored answers and their bytes.
func (c *Cache) Size() (n int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.teams {
		n += len(s.items)
		bytes += s.bytes
	}
	return n, bytes
}
