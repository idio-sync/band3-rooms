// Command run is a pretend GitHub on this machine, for trying band3 and
// band3-reports together without a repository (see the README's Bug reports).
// Its issues are at http://<listen>/ as text.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/idio-sync/band3-rooms/internal/reports/fakegithub"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:19535", "the address to listen on")
	repo := flag.String("repo", "someone/reports", "the repository it has")
	key := flag.String("key", "fake-app-key.pem", "where to write a private key for band3-reports' -app-key")
	flag.Parse()
	if err := os.WriteFile(*key, fakegithub.KeyPEM(), 0o600); err != nil {
		log.Fatal(err)
	}
	fake := fakegithub.New(*repo)
	http.Handle("/", fake)
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		fake.Lock()
		defer fake.Unlock()
		for _, i := range fake.Issues {
			fmt.Fprintf(w, "#%d [%s] %s (%s)\n%s\n", i.Number, i.State, i.Title, strings.Join(i.LabelNames(), ", "), i.Body)
			for _, c := range i.Said {
				fmt.Fprintf(w, "---- comment\n%s\n", c)
			}
			fmt.Fprintln(w, "========")
		}
	})
	log.Printf("a pretend GitHub with %s on http://%s", *repo, *listen)
	log.Fatal(http.ListenAndServe(*listen, nil))
}
