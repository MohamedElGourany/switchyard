// Package config reads the configuration file.
//
// The file is JSON in which // starts a comment. Everything in it is checked
// before it is used, and a member that is not known is an error: a misspelled
// limit must not become no limit.
package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/chat"
	"github.com/MohamedElGourany/switchyard/internal/money"
)

type Config struct {
	Listen        string   `json:"listen"`
	DataDir       string   `json:"data_dir"`
	Timezone      string   `json:"timezone"` // decides when a day begins, for budgets
	MaxBodyMB     int64    `json:"max_body_mb"`
	RetainDays    int      `json:"retain_days"`
	ShutdownGrace Duration `json:"shutdown_grace"`
	OpenMetrics   bool     `json:"open_metrics"` // /metrics without the admin token
	UnknownCost   string   `json:"unknown_cost"` // "reserve" or "estimate"
	Redact        []string `json:"redact"`       // more patterns to remove from stored content

	Upstreams map[string]*Upstream `json:"upstreams"`
	Models    map[string]*Model    `json:"models"`
	Routes    map[string]*Route    `json:"routes"`
	Teams     map[string]*Team     `json:"teams"`
	Keys      map[string]*Key      `json:"keys"`
	Budgets   map[string]*Budget   `json:"budgets"`

	Location  *time.Location   `json:"-"`
	Redactors []*regexp.Regexp `json:"-"`
}

// Upstream is an API that Switchyard calls.
type Upstream struct {
	Format        chat.Format `json:"format"`
	BaseURL       string      `json:"base_url"` // as in the SDK of that API
	KeyEnv        string      `json:"key_env"`  // empty for servers that want no key
	MaxConcurrent int         `json:"max_concurrent"`
	QueueTimeout  Duration    `json:"queue_timeout"`
	AllowHTTP     bool        `json:"allow_http"` // without encryption, to other machines
	OldMaxTokens  bool        `json:"old_max_tokens"`
	Breaker       Breaker     `json:"breaker"`

	Name string `json:"-"`
	Key  string `json:"-"` // from the environment
	URL  string `json:"-"` // of the endpoint
}

// Breaker decides when an upstream is left alone.
type Breaker struct {
	Window      Duration `json:"window"`
	MinRequests int      `json:"min_requests"`
	FailPercent int      `json:"fail_percent"`
	OpenFor     Duration `json:"open_for"` // doubles with every failed probe
	MaxOpenFor  Duration `json:"max_open_for"`
}

// Model is one model at one upstream, with its price.
type Model struct {
	Upstream       string `json:"upstream"`
	Model          string `json:"model"` // its name there
	ContextTokens  int64  `json:"context_tokens"`
	MaxOutput      int64  `json:"max_output_tokens"`
	DefaultOutput  int64  `json:"default_output_tokens"`
	MaxImageTokens int64  `json:"max_image_tokens"`
	Price          Prices `json:"price"`

	Name string `json:"-"`
}

// Prices are in dollars per million tokens. All five must be given: a price
// that is missing would have to be guessed.
type Prices struct {
	Input      *Price `json:"input"`
	CacheRead  *Price `json:"cache_read"`
	WriteShort *Price `json:"cache_write_short"`
	WriteLong  *Price `json:"cache_write_long"`
	Output     *Price `json:"output"`
}

// Route is a name that clients ask for.
type Route struct {
	Try           []string `json:"try"`
	MayDrop       []string `json:"may_drop"`
	MaxAttempts   int      `json:"max_attempts"`
	StartTimeout  Duration `json:"start_timeout"`  // until a stream begins
	AnswerTimeout Duration `json:"answer_timeout"` // for an answer in one piece
	IdleTimeout   Duration `json:"idle_timeout"`   // between two pieces of a stream
	Deadline      Duration `json:"deadline"`       // for all attempts together, until the answer begins
	HedgeAfter    Duration `json:"hedge_after"`    // 0 is off

	Name string `json:"-"`
}

type Team struct {
	Weight        int      `json:"weight"`
	RPM           int64    `json:"requests_per_minute"`
	TPM           int64    `json:"tokens_per_minute"`
	MaxConcurrent int64    `json:"max_concurrent"`
	Routes        []string `json:"routes"` // empty allows all
	Cache         *Cache   `json:"cache"`
	StoreContent  bool     `json:"store_content"`
	AllowUnpriced bool     `json:"allow_unpriced"`

	Name string `json:"-"`
}

type Cache struct {
	TTL   Duration `json:"ttl"`
	MaxMB int64    `json:"max_mb"`
}

type Key struct {
	Team          string `json:"team"`
	Hash          string `json:"hash"` // "sha256:" and 64 hex digits
	RPM           int64  `json:"requests_per_minute"`
	TPM           int64  `json:"tokens_per_minute"`
	MaxConcurrent int64  `json:"max_concurrent"`
	Disabled      bool   `json:"disabled"`

	Name string   `json:"-"`
	Sum  [32]byte `json:"-"`
}

// Budget limits what a team, a key or a model may cost. The conditions that are
// set must all apply; without any, the budget is for everything.
type Budget struct {
	Team   string  `json:"team"`
	Key    string  `json:"key"`
	Model  string  `json:"model"`
	Window string  `json:"window"` // "day" or "month"
	Soft   *Amount `json:"soft"`
	Hard   *Amount `json:"hard"`

	Name string `json:"-"`
}

// Duration is written like "1m30s".
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err == nil && v < 0 {
		err = errors.New("must not be negative")
	}
	*d = Duration(v)
	return err
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// Amount and Price are written as a number or as a string. Neither passes
// through floating point.
type Amount money.Amount

func (a *Amount) UnmarshalJSON(b []byte) error {
	v, err := money.Parse(strings.Trim(string(b), `"`))
	*a = Amount(v)
	return err
}

type Price money.Price

func (p *Price) UnmarshalJSON(b []byte) error {
	v, err := money.ParsePrice(strings.Trim(string(b), `"`))
	*p = Price(v)
	return err
}

// Load reads and checks a file. The keys of the upstreams come from getenv.
func Load(path string, getenv func(string) string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(b, getenv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse checks everything and reports all problems at once.
func Parse(b []byte, getenv func(string) string) (*Config, error) {
	c := &Config{
		Listen: "127.0.0.1:9500", DataDir: "data", Timezone: "UTC", MaxBodyMB: 32, RetainDays: 90,
		ShutdownGrace: Duration(30 * time.Second), UnknownCost: "reserve",
	}
	plain := stripComments(b)
	if err := json.Unmarshal(plain, c, json.RejectUnknownMembers(true)); err != nil {
		var syn *jsontext.SyntacticError
		if errors.As(err, &syn) {
			return nil, fmt.Errorf("line %d: %w", 1+bytes.Count(plain[:min(int(syn.ByteOffset), len(plain))], []byte("\n")), err)
		}
		return nil, err
	}
	var k checker
	c.check(&k, getenv)
	if len(k) > 0 {
		return nil, errors.Join(k...)
	}
	return c, nil
}

// stripComments replaces comments with spaces, so that positions stay right.
func stripComments(b []byte) []byte {
	out := bytes.Clone(b)
	quoted := false
	for i := 0; i < len(out); i++ {
		switch {
		case quoted && out[i] == '\\':
			i++
		case out[i] == '"':
			quoted = !quoted
		case !quoted && out[i] == '/' && i+1 < len(out) && out[i+1] == '/':
			for ; i < len(out) && out[i] != '\n'; i++ {
				out[i] = ' '
			}
		}
	}
	return out
}

type checker []error

func (k *checker) add(format string, args ...any) { *k = append(*k, fmt.Errorf(format, args...)) }

func orDefault[T comparable](v *T, d T) {
	var zero T
	if *v == zero {
		*v = d
	}
}

var nameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

// Members that carry the request itself. Leaving them out would change it.
var neverDrop = []string{
	"model", "messages", "system", "role", "content", "type", "text", "tools", "name", "id", "input", "source", "function",
	"arguments", "parameters", "input_schema", "tool_calls", "tool_call_id", "tool_use_id", "max_tokens", "max_completion_tokens",
	"stream", "url", "data", "image_url", "file", "file_data", "media_type", "json_schema", "schema", "format",
}

func (c *Config) check(k *checker, getenv func(string) string) {
	var err error
	if c.Location, err = time.LoadLocation(c.Timezone); err != nil {
		k.add("timezone: %v", err)
	}
	if c.UnknownCost != "reserve" && c.UnknownCost != "estimate" {
		k.add(`unknown_cost: must be "reserve" or "estimate"`)
	}
	if c.MaxBodyMB < 1 {
		k.add("max_body_mb: must be at least 1")
	}
	if c.RetainDays < 32 {
		k.add("retain_days: must be at least 32, because a restart reads the spending of the month from the log")
	}
	for _, p := range c.Redact {
		re, err := regexp.Compile(p)
		if err != nil {
			k.add("redact: %v", err)
		}
		c.Redactors = append(c.Redactors, re)
	}
	for _, g := range []struct {
		what  string
		names []string
	}{
		{"upstreams", slices.Sorted(maps.Keys(c.Upstreams))}, {"models", slices.Sorted(maps.Keys(c.Models))},
		{"teams", slices.Sorted(maps.Keys(c.Teams))}, {"keys", slices.Sorted(maps.Keys(c.Keys))}, {"budgets", slices.Sorted(maps.Keys(c.Budgets))},
	} {
		for _, name := range g.names {
			if !nameRule.MatchString(name) {
				k.add("%s.%s: names consist of a-z, 0-9, '.' and '-'", g.what, name)
			}
		}
	}
	if len(c.Routes) == 0 {
		k.add("routes: there are none, so no request could be answered")
	}
	for name, u := range c.Upstreams {
		u.Name = name
		u.check(k, "upstreams."+name, getenv)
	}
	for name, m := range c.Models {
		m.Name = name
		m.check(k, "models."+name, c)
	}
	for name, r := range c.Routes {
		r.Name = name
		r.check(k, "routes."+name, c)
	}
	for name, t := range c.Teams {
		t.Name = name
		at := "teams." + name
		orDefault(&t.Weight, 1)
		if t.Weight < 1 || t.RPM < 0 || t.TPM < 0 || t.MaxConcurrent < 0 {
			k.add("%s: limits must not be negative", at)
		}
		if t.Cache != nil {
			orDefault(&t.Cache.MaxMB, 64)
			if t.Cache.TTL <= 0 || t.Cache.MaxMB < 1 {
				k.add("%s.cache: ttl and max_mb must be positive", at)
			}
		}
		for _, r := range t.Routes {
			if c.Routes[r] == nil {
				k.add("%s.routes: there is no route %q", at, r)
			}
		}
	}
	for name, key := range c.Keys {
		key.Name = name
		at := "keys." + name
		if c.Teams[key.Team] == nil {
			k.add("%s: there is no team %q", at, key.Team)
		}
		if key.RPM < 0 || key.TPM < 0 || key.MaxConcurrent < 0 {
			k.add("%s: limits must not be negative", at)
		}
		digits, ok := strings.CutPrefix(key.Hash, "sha256:")
		sum, err := hex.DecodeString(digits)
		if !ok || err != nil || len(sum) != 32 {
			k.add("%s.hash: expected \"sha256:\" and 64 hex digits, as \"switchyard key\" prints them", at)
			continue
		}
		key.Sum = [32]byte(sum)
	}
	for name, b := range c.Budgets {
		b.Name = name
		b.check(k, "budgets."+name, c)
	}
}

func (u *Upstream) check(k *checker, at string, getenv func(string) string) {
	orDefault(&u.MaxConcurrent, 64)
	orDefault(&u.QueueTimeout, Duration(20*time.Second))
	orDefault(&u.Breaker.Window, Duration(10*time.Second))
	orDefault(&u.Breaker.MinRequests, 5)
	orDefault(&u.Breaker.FailPercent, 50)
	orDefault(&u.Breaker.OpenFor, Duration(5*time.Second))
	orDefault(&u.Breaker.MaxOpenFor, Duration(time.Minute))
	if u.MaxConcurrent < 1 || u.Breaker.MinRequests < 1 || u.Breaker.FailPercent < 1 || u.Breaker.FailPercent > 100 {
		k.add("%s: max_concurrent, min_requests and fail_percent must be positive, the last at most 100", at)
	}
	path := ""
	switch u.Format {
	case chat.Anthropic:
		path = "/v1/messages"
	case chat.OpenAI:
		path = "/chat/completions"
	default:
		k.add(`%s.format: must be "anthropic" or "openai"`, at)
	}
	parsed, err := url.Parse(u.BaseURL)
	if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" {
		k.add("%s.base_url: %q is not a plain http or https address", at, u.BaseURL)
	} else if parsed.Scheme == "http" && !u.AllowHTTP && !loopback(parsed.Hostname()) {
		k.add("%s.base_url: would send the key and all prompts without encryption. Use https, or set allow_http", at)
	}
	u.URL = strings.TrimRight(u.BaseURL, "/") + path
	if u.KeyEnv != "" {
		if u.Key = getenv(u.KeyEnv); u.Key == "" {
			k.add("%s.key_env: the environment variable %s is not set", at, u.KeyEnv)
		}
	}
}

func loopback(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && ip.IsLoopback()
}

func (m *Model) check(k *checker, at string, c *Config) {
	if c.Upstreams[m.Upstream] == nil {
		k.add("%s: there is no upstream %q", at, m.Upstream)
	}
	if m.Model == "" {
		k.add("%s.model: is missing", at)
	}
	orDefault(&m.DefaultOutput, m.MaxOutput)
	orDefault(&m.MaxImageTokens, 16_000)
	if m.ContextTokens < 1 || m.MaxOutput < 1 || m.MaxOutput > m.ContextTokens || m.DefaultOutput > m.MaxOutput || m.DefaultOutput < 1 || m.MaxImageTokens < 1 {
		k.add("%s: needs context_tokens and max_output_tokens, and default_output_tokens may not be above the latter", at)
	}
	p := m.Price
	if p.Input == nil || p.Output == nil || p.CacheRead == nil || p.WriteShort == nil || p.WriteLong == nil {
		k.add("%s.price: needs input, cache_read, cache_write_short, cache_write_long and output. If the provider makes no difference, repeat the input price", at)
	}
}

func (r *Route) check(k *checker, at string, c *Config) {
	if len(r.Try) == 0 {
		k.add("%s.try: is empty", at)
	}
	for i, m := range r.Try {
		if c.Models[m] == nil {
			k.add("%s.try: there is no model %q", at, m)
		}
		if slices.Contains(r.Try[:i], m) {
			k.add("%s.try: names %q twice. Use max_attempts to try again", at, m)
		}
	}
	for _, name := range r.MayDrop {
		if slices.Contains(neverDrop, name) {
			k.add("%s.may_drop: %q is part of the request itself", at, name)
		}
	}
	orDefault(&r.MaxAttempts, max(3, len(r.Try)))
	orDefault(&r.StartTimeout, Duration(60*time.Second))
	orDefault(&r.AnswerTimeout, Duration(10*time.Minute))
	orDefault(&r.IdleTimeout, Duration(2*time.Minute))
	orDefault(&r.Deadline, Duration(15*time.Minute))
	if r.MaxAttempts < 1 {
		k.add("%s.max_attempts: must be positive", at)
	}
}

func (b *Budget) check(k *checker, at string, c *Config) {
	if b.Window != "day" && b.Window != "month" {
		k.add(`%s.window: must be "day" or "month"`, at)
	}
	if b.Soft == nil && b.Hard == nil {
		k.add("%s: needs a soft or a hard limit", at)
	}
	if b.Soft != nil && b.Hard != nil && *b.Soft > *b.Hard {
		k.add("%s: the soft limit is above the hard one", at)
	}
	if b.Team != "" && c.Teams[b.Team] == nil {
		k.add("%s: there is no team %q", at, b.Team)
	}
	if b.Key != "" && c.Keys[b.Key] == nil {
		k.add("%s: there is no key %q", at, b.Key)
	}
	if b.Model != "" && c.Models[b.Model] == nil {
		k.add("%s: there is no model %q", at, b.Model)
	}
}

// Cost is what an answer costs.
func (m *Model) Cost(u chat.Usage) money.Amount {
	var s money.Sum
	s.Add(u.Input, money.Price(*m.Price.Input))
	s.Add(u.CacheRead, money.Price(*m.Price.CacheRead))
	s.Add(u.WriteShort, money.Price(*m.Price.WriteShort))
	s.Add(u.WriteLong, money.Price(*m.Price.WriteLong))
	s.Add(u.Output, money.Price(*m.Price.Output))
	return s.Total()
}

// MostExpensiveInput is the highest price that a token of the prompt can have.
func (m *Model) MostExpensiveInput() money.Price {
	p := m.Price
	return money.Price(max(*p.Input, *p.CacheRead, *p.WriteShort, *p.WriteLong))
}
