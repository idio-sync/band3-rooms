// Command band3-party passes a band3 party's guest page on to phones anywhere. It
// runs beside band3-rooms, behind Caddy, as a service of its own, so that
// nothing sent to it can take Rooms down.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/idio-sync/band3-rooms/internal/party"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

type options struct {
	listen, keys, traffic string
	pushKey, contact      string
	monthMB               int64
	limits                party.Limits
	version               bool
}

// envNames maps each flag that has one to its environment variable.
var envNames = map[string]string{
	"listen": "PARTY_LISTEN", "keys": "PARTY_KEYS", "traffic-file": "PARTY_TRAFFIC_FILE",
	"push-key-file": "PARTY_PUSH_KEY_FILE", "contact": "PARTY_CONTACT",
	"parties": "PARTY_PARTIES", "phones": "PARTY_PHONES", "month-mb": "PARTY_MONTH_MB",
}

func main() { os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr)) }

func parseArgs(args []string, getenv func(string) string, out io.Writer) (options, error) {
	o := options{limits: party.DefaultLimits()}
	fs := flag.NewFlagSet("band3-party", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&o.listen, "listen", "127.0.0.1:19536", "the address to serve on (/p/; GET /stats); keep it on localhost, behind a proxy")
	fs.StringVar(&o.keys, "keys", "", "access keys, separated by commas: with any, only a band3 that has one can open a party. \"open\" for anyone")
	fs.StringVar(&o.traffic, "traffic-file", "", "a file to keep the month's traffic in over a restart")
	fs.StringVar(&o.pushKey, "push-key-file", "", "a file for the key notifications are signed with, made when it isn't there; without one, phones subscribe again after a restart")
	fs.StringVar(&o.contact, "contact", "https://github.com/idio-sync/band3-rooms", "an https address or mailto: of whoever runs this, which the browser makers' push servers are told")
	fs.IntVar(&o.limits.Parties, "parties", o.limits.Parties, "parties at once")
	fs.IntVar(&o.limits.Phones, "phones", o.limits.Phones, "phones in a party")
	fs.Int64Var(&o.monthMB, "month-mb", o.limits.MonthBytes/1_000_000, "MB sent in a month before no new party is taken")
	fs.BoolVar(&o.version, "version", false, "print the version and exit")
	for name, env := range envNames {
		if value := strings.TrimSpace(getenv(env)); value != "" {
			if err := fs.Set(name, value); err != nil {
				return o, fmt.Errorf("%s: %v", env, err)
			}
		}
	}
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if o.version {
		return o, nil
	}
	if o.limits.Parties < 1 || o.limits.Phones < 1 || o.monthMB < 1 {
		return o, errors.New("-parties, -phones and -month-mb must be at least 1")
	}
	if !strings.HasPrefix(o.contact, "https://") && !strings.HasPrefix(o.contact, "mailto:") {
		return o, errors.New("-contact must be an https address or mailto:")
	}
	o.limits.MonthBytes = o.monthMB * 1_000_000
	// said out loud, so that a forgotten setting doesn't open it to everyone
	if o.keys == "" {
		return o, errors.New("needs -keys (PARTY_KEYS): access keys, or \"open\" for anyone")
	}
	return o, nil
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fail := func(code int, err error) int {
		fmt.Fprintf(stderr, "band3-party: %v\n", err)
		return code
	}
	o, err := parseArgs(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return fail(2, err)
	}
	if o.version {
		fmt.Fprintln(stdout, version)
		return 0
	}
	// journald times the lines
	log := func(line string) { fmt.Fprintln(stdout, line) }
	var keys []string
	who := "anyone"
	if o.keys != "open" {
		keys = strings.Split(o.keys, ",")
		who = "people with an access key"
	}
	service, err := party.New(o.limits, keys, o.traffic, o.pushKey, o.contact, log)
	if err != nil {
		return fail(2, err)
	}
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return fail(1, err)
	}
	log(fmt.Sprintf("band3-party %s on http://%s, for %s", version, ln.Addr(), who))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	web := &http.Server{
		Handler: service.Handler(), ReadHeaderTimeout: 5 * time.Second,
		// longer than a request is held for: either would cut it short
		ReadTimeout: 80 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- web.Serve(ln) }()
	tidied := make(chan struct{})
	go func() {
		service.Run(ctx)
		close(tidied)
	}()

	code := 0
	select {
	case <-ctx.Done():
	case err := <-served:
		code = fail(1, err)
	}
	stop()
	service.Stop()
	last, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = web.Shutdown(last)
	<-tidied
	log("stopped")
	return code
}
