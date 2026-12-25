// Package metrics keeps counters and writes them in the Prometheus text format.
package metrics

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Set is a collection of metrics. The names of labels are given once, when the
// metric is made.
type Set struct {
	mu       sync.Mutex
	families []family
}

type family interface{ write(w io.Writer) }

func (s *Set) add(f family) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.families = append(s.families, f)
}

// Write prints all metrics.
func (s *Set) Write(w io.Writer) {
	s.mu.Lock()
	families := slices.Clone(s.families)
	s.mu.Unlock()
	for _, f := range families {
		f.write(w)
	}
}

type head struct {
	name, help, kind string
	labels           []string
}

func (h head) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", h.name, h.help, h.name, h.kind)
}

var escaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// format joins label names with values that are separated by a zero byte.
func (h head) format(key, extra string) string {
	var parts []string
	if len(h.labels) > 0 {
		for i, v := range strings.Split(key, "\x00") {
			parts = append(parts, h.labels[i]+`="`+escaper.Replace(v)+`"`)
		}
	}
	if extra != "" {
		parts = append(parts, extra)
	}
	if len(parts) == 0 {
		return ""
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func number(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// Counter only goes up.
type Counter struct {
	head
	mu     sync.Mutex
	values map[string]float64
}

func (s *Set) Counter(name, help string, labels ...string) *Counter {
	c := &Counter{head: head{name, help, "counter", labels}, values: map[string]float64{}}
	if len(labels) == 0 {
		c.values[""] = 0
	}
	s.add(c)
	return c
}

func (c *Counter) Add(v float64, labels ...string) {
	c.mu.Lock()
	c.values[strings.Join(labels, "\x00")] += v
	c.mu.Unlock()
}

func (c *Counter) write(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.head.write(w)
	for _, k := range slices.Sorted(maps.Keys(c.values)) {
		fmt.Fprintf(w, "%s%s %s\n", c.name, c.format(k, ""), number(c.values[k]))
	}
}

// Gauge asks for its values when they are needed.
type Gauge struct {
	head
	read func(set func(v float64, labels ...string))
}

func (s *Set) Gauge(name, help string, labels []string, read func(set func(v float64, labels ...string))) {
	s.add(&Gauge{head{name, help, "gauge", labels}, read})
}

func (g *Gauge) write(w io.Writer) {
	g.head.write(w)
	values := map[string]float64{}
	g.read(func(v float64, labels ...string) { values[strings.Join(labels, "\x00")] = v })
	for _, k := range slices.Sorted(maps.Keys(values)) {
		fmt.Fprintf(w, "%s%s %s\n", g.name, g.format(k, ""), number(values[k]))
	}
}

// Histogram counts how many values are below each border.
type Histogram struct {
	head
	borders []float64
	mu      sync.Mutex
	series  map[string]*series
}

type series struct {
	counts []uint64
	sum    float64
	n      uint64
}

func (s *Set) Histogram(name, help string, borders []float64, labels ...string) *Histogram {
	h := &Histogram{head: head{name, help, "histogram", labels}, borders: borders, series: map[string]*series{}}
	s.add(h)
	return h
}

func (h *Histogram) Observe(v float64, labels ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := strings.Join(labels, "\x00")
	s := h.series[key]
	if s == nil {
		s = &series{counts: make([]uint64, len(h.borders))}
		h.series[key] = s
	}
	if i, _ := slices.BinarySearch(h.borders, v); i < len(s.counts) {
		s.counts[i]++
	}
	s.sum += v
	s.n++
}

func (h *Histogram) write(w io.Writer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.head.write(w)
	for _, k := range slices.Sorted(maps.Keys(h.series)) {
		s := h.series[k]
		var below uint64
		for i, b := range h.borders {
			below += s.counts[i]
			fmt.Fprintf(w, "%s_bucket%s %d\n", h.name, h.format(k, `le="`+number(b)+`"`), below)
		}
		fmt.Fprintf(w, "%s_bucket%s %d\n", h.name, h.format(k, `le="+Inf"`), s.n)
		fmt.Fprintf(w, "%s_sum%s %s\n%s_count%s %d\n", h.name, h.format(k, ""), number(s.sum), h.name, h.format(k, ""), s.n)
	}
}
