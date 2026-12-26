// Command switchyard is a proxy between applications and their AI providers.
package main

import (
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
	"github.com/MohamedElGourany/switchyard/internal/journal"
)

const usage = `Switchyard stands between your apps and their AI providers.

  switchyard demo                      see it work, without any key
  switchyard key -team T -name N       make a key for an app
  switchyard check [-config FILE]      check a configuration
  switchyard serve [-config FILE]      run
  switchyard journal DIR               read all records of a stopped server, as JSON lines
  switchyard bench                     measure what the proxy costs

"switchyard COMMAND -h" lists the options of a command.
`

type command func(args []string, out, errs io.Writer) error

var commands = map[string]command{
	"serve": serve, "demo": demo, "key": newKey, "check": check, "journal": dump, "bench": bench,
}

func main() {
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	err := commands[os.Args[1]](os.Args[2:], os.Stdout, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "switchyard:", err)
		os.Exit(1)
	}
}

func flags(name string, errs io.Writer) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(errs)
	return f
}

// parse refuses arguments that no flag has taken.
func parse(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	return nil
}

func newKey(args []string, out, errs io.Writer) error {
	f := flags("key", errs)
	team := f.String("team", "", "the team that pays")
	name := f.String("name", "", "what uses the key, for example search-prod")
	if err := parse(f, args); err != nil {
		return err
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`).MatchString(*name) || *team == "" {
		return errors.New("needs -team, and -name with a-z, 0-9, '.' and '-'")
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	key, hash := gateway.NewKey(*name, secret)
	fmt.Fprintf(out, "Give this to the app. It is shown only once:\n\n  %s\n\nAnd put this under \"keys\" in the configuration:\n\n  %q: { \"team\": %q, \"hash\": %q }\n", key, *name, *team, hash)
	return nil
}

func check(args []string, out, errs io.Writer) error {
	f := flags("check", errs)
	path := f.String("config", "switchyard.json", "the configuration file")
	noKeys := f.Bool("without-provider-keys", false, "do not ask for the environment variables")
	if err := parse(f, args); err != nil {
		return err
	}
	env := os.Getenv
	if *noKeys {
		env = func(string) string { return "unset" }
	}
	c, err := config.Load(*path, env)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s is fine: %d upstreams, %d models, %d routes, %d teams, %d keys, %d budgets.\n",
		*path, len(c.Upstreams), len(c.Models), len(c.Routes), len(c.Teams), len(c.Keys), len(c.Budgets))
	for _, w := range warnings(c) {
		fmt.Fprintln(out, "Note:", w)
	}
	return nil
}

// warnings are about things that are allowed and often not meant.
func warnings(c *config.Config) []string {
	var out []string
	for name := range c.Teams {
		covered := false
		for _, b := range c.Budgets {
			covered = covered || b.Hard != nil && b.Key == "" && b.Model == "" && (b.Team == "" || b.Team == name)
		}
		if !covered {
			out = append(out, fmt.Sprintf("team %s has no hard budget", name))
		}
	}
	for name, r := range c.Routes {
		formats := map[string]bool{}
		for _, m := range r.Try {
			formats[string(c.Upstreams[c.Models[m].Upstream].Format)] = true
		}
		if len(formats) == 2 && len(r.MayDrop) == 0 {
			out = append(out, fmt.Sprintf("route %s changes the format on failover, and without may_drop some requests cannot follow", name))
		}
	}
	if c.UnknownCost == "estimate" {
		out = append(out, "unknown_cost is \"estimate\", so hard limits can be passed when answers are cut off")
	}
	slices.Sort(out)
	return out
}

func dump(args []string, out, errs io.Writer) error {
	f := flags("journal", errs)
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 1 {
		return errors.New("needs the data folder")
	}
	// Opening makes a journal where there is none, and a wrong path should not.
	if list, err := filepath.Glob(filepath.Join(f.Arg(0), "*.log")); err != nil || len(list) == 0 {
		return fmt.Errorf("there is no journal in %s", f.Arg(0))
	}
	j, rep, err := journal.Open(f.Arg(0), journal.Options{MaxSegment: 1 << 40, SyncEvery: time.Hour}, func(_ journal.Pos, b []byte) error {
		_, err := fmt.Fprintf(out, "%s\n", b)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(errs, "%d records in %d files. %d bytes at the end were not a record.\n", rep.Records, rep.Segments, rep.Cut)
	return j.Close()
}

// short makes room in tables.
func short(s string, n int) string {
	if len(s) <= n {
		return s + strings.Repeat(" ", n-len(s))
	}
	return s[:n-1] + "…"
}
