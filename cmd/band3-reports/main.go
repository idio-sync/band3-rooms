// Command band3-reports takes the bug reports band3 sends and passes them on to
// a private GitHub repository. It runs beside band3-rooms, behind Caddy, as a
// service of its own, so that nothing sent to it can take Rooms down.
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/idio-sync/band3-rooms/internal/reports"
)

// version is set at build time (-ldflags "-X main.version=...").
var version = "dev"

type options struct {
	listen, dir, api, repo, appID, keyFile string
	limits                                 reports.Limits
	version                                bool
}

// envNames maps each flag that has one to its environment variable.
var envNames = map[string]string{
	"listen": "REPORTS_LISTEN", "dir": "REPORTS_DIR", "repo": "REPORTS_REPO", "app-id": "REPORTS_APP_ID",
	"app-key": "REPORTS_APP_KEY", "github-api": "REPORTS_GITHUB_API", "per-day": "REPORTS_PER_DAY",
	"queue-mb": "REPORTS_QUEUE_MB", "month-mb": "REPORTS_MONTH_MB",
}

func main() { os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr)) }

// megabytes is a limit given in millions of bytes.
type megabytes int64

func (m *megabytes) String() string { return strconv.FormatInt(int64(*m)/1_000_000, 10) }

func (m *megabytes) Set(s string) error {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	if err != nil || n < 1 {
		return errors.New("not a number of MB")
	}
	*m = megabytes(n * 1_000_000)
	return nil
}

func parseArgs(args []string, getenv func(string) string, out io.Writer) (options, error) {
	o := options{limits: reports.DefaultLimits()}
	fs := flag.NewFlagSet("band3-reports", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.StringVar(&o.listen, "listen", "127.0.0.1:19534", "the address to take reports on (POST /reports; GET /stats); keep it on localhost, behind a proxy")
	fs.StringVar(&o.dir, "dir", "", "the folder for reports on their way and what's remembered of them")
	fs.StringVar(&o.repo, "repo", "", "the private repository reports go to, owner/name")
	fs.StringVar(&o.appID, "app-id", "", "the GitHub App's ID, or its client ID")
	fs.StringVar(&o.keyFile, "app-key", "", "the GitHub App's private key, a .pem file")
	fs.StringVar(&o.api, "github-api", "https://api.github.com", "GitHub's API, for tests")
	fs.IntVar(&o.limits.PerDay, "per-day", o.limits.PerDay, "reports one address may send in 24 hours")
	fs.Var((*megabytes)(&o.limits.QueueBytes), "queue-mb", "MB of reports that may wait on disk")
	fs.Var((*megabytes)(&o.limits.MonthBytes), "month-mb", "MB of reports passed on in a month; more wait for the next")
	fs.BoolVar(&o.version, "version", false, "print the version and exit")
	for name, env := range envNames {
		if value := strings.TrimSpace(getenv(env)); value != "" {
			if err := fs.Set(name, value); err != nil {
				return o, fmt.Errorf("%s=%q: %v", env, value, err)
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
	for _, need := range []struct{ value, name string }{
		{o.dir, "dir"}, {o.repo, "repo"}, {o.appID, "app-id"}, {o.keyFile, "app-key"},
	} {
		if need.value == "" {
			return o, fmt.Errorf("needs -%s (%s)", need.name, envNames[need.name])
		}
	}
	if o.limits.PerDay < 1 {
		return o, errors.New("-per-day must be at least 1")
	}
	return o, nil
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fail := func(code int, err error) int {
		fmt.Fprintf(stderr, "band3-reports: %v\n", err)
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
	key, err := os.ReadFile(o.keyFile)
	if err != nil {
		return fail(2, err)
	}
	github, err := reports.NewGitHub(o.api, o.repo, o.appID, key)
	if err != nil {
		return fail(2, err)
	}
	service, err := reports.Open(o.dir, github, o.limits, log)
	if err != nil {
		return fail(2, err)
	}
	ln, err := net.Listen("tcp", o.listen)
	if err != nil {
		return fail(1, err)
	}
	log(fmt.Sprintf("band3-reports %s on http://%s, for %s; %d waiting", version, ln.Addr(), o.repo, service.Waiting()))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	web := &http.Server{
		Handler: service.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 60 * time.Second,
		WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- web.Serve(ln) }()
	passed := make(chan struct{})
	go func() {
		service.Run(ctx)
		close(passed)
	}()

	code := 0
	select {
	case <-ctx.Done():
	case err := <-served:
		code = fail(1, err)
	}
	stop()
	last, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = web.Shutdown(last)
	select {
	case <-passed:
	case <-last.Done():
	}
	log("stopped")
	return code
}
