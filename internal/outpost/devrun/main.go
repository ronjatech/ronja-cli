// Command devrun is the debug outpost: the outpost's worker in the
// foreground, for an engineer to watch what an outpost does, on a Mac too
// (outpost.Foreground). Never released: .goreleaser.yaml builds only
// cmd/ronja and cmd/ronja-outpost.
//
//	go run ./internal/outpost/devrun --code <code> --allow 10.20.0.14:1433 [--url …] [--relay http://localhost:8090]
//
// Run again without --code, it runs the outpost its folder holds.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ronjatech/ronja-cli/internal/outpost"
)

const devURL = "https://dev.ronja.tech"

type list []string

func (l *list) String() string     { return strings.Join(*l, " ") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	opts := outpost.ForegroundOptions{Out: os.Stdout}
	var allow, dns, relays list
	flag.StringVar(&opts.Code, "code", "", "the link code from Ronja; links the folder afresh")
	flag.Var(&allow, "allow", "a private range the outpost may reach, with ports and protocol: <range>[:<ports>][/udp]; repeat for more")
	flag.Var(&dns, "dns", "a DNS suffix the outpost answers names under, such as factory.local; repeat for more")
	flag.StringVar(&opts.URL, "url", "", "the Ronja server (default "+devURL+" to link, then the one the folder is linked to)")
	flag.Var(&relays, "relay", "a relay to hold in place of those Ronja names: https://<host>, or http://<this machine>:<port>; repeat for more")
	home, _ := os.UserHomeDir()
	flag.StringVar(&opts.Dir, "dir", filepath.Join(home, ".ronja-outpost-dev"), "the folder holding the outpost's config, key and state")
	flag.Parse()
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "devrun: unexpected arguments %q\n", flag.Args())
		os.Exit(2)
	}
	opts.Allow, opts.DNS, opts.Relays = allow, dns, relays
	if opts.URL == "" && opts.Code != "" {
		opts.URL = devURL
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := outpost.Foreground(ctx, opts); err != nil {
		fmt.Fprintln(os.Stderr, "devrun:", err)
		os.Exit(1)
	}
}
