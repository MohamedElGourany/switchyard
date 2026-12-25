package metrics

import (
	"strings"
	"testing"
)

func TestFormat(t *testing.T) {
	var s Set
	c := s.Counter("a_total", "Things.", "team", "why")
	c.Add(1, "x", "a \"quote\"\n")
	c.Add(2.5, "x", "a \"quote\"\n")
	s.Counter("b_total", "Nothing yet.")
	h := s.Histogram("t_seconds", "Time.", []float64{0.1, 1}, "m")
	h.Observe(0.1, "z")
	h.Observe(0.5, "z")
	h.Observe(7, "z")
	s.Gauge("g", "Now.", nil, func(set func(float64, ...string)) { set(3) })
	var b strings.Builder
	s.Write(&b)
	want := `# HELP a_total Things.
# TYPE a_total counter
a_total{team="x",why="a \"quote\"\n"} 3.5
# HELP b_total Nothing yet.
# TYPE b_total counter
b_total 0
# HELP t_seconds Time.
# TYPE t_seconds histogram
t_seconds_bucket{m="z",le="0.1"} 1
t_seconds_bucket{m="z",le="1"} 2
t_seconds_bucket{m="z",le="+Inf"} 3
t_seconds_sum{m="z"} 7.6
t_seconds_count{m="z"} 3
# HELP g Now.
# TYPE g gauge
g 3
`
	if b.String() != want {
		t.Errorf("got\n%s", b.String())
	}
}
