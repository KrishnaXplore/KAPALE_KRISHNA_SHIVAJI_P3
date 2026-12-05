// Command p3 is the single service binary: `p3 migrate` applies the
// database migrations; `p3 gateway` and `p3 replica` serve the API;
// `p3 credentials issue` and `p3 token` are bootstrap and development tools.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"time"
	_ "time/tzdata"

	"p3/internal/postgres"
	"p3/migrations"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "migrate":
		err = migrate(os.Args[2:])
	case "gateway":
		err = gatewayCmd(os.Args[2:])
	case "replica":
		err = replica(os.Args[2:])
	case "credentials":
		err = credentials(os.Args[2:])
	case "token":
		err = token(os.Args[2:])
	case "healthcheck":
		err = healthcheck(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "p3:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: p3 migrate | gateway | replica | credentials issue | token keygen|mint | healthcheck <url>  (-h for flags)")
	os.Exit(2)
}

// healthcheck performs an HTTP GET against url and exits 0 iff status is 200.
func healthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ExitOnError)
	timeout := fs.Duration("timeout", 2*time.Second, "request timeout")
	fs.Parse(args) //nolint:errcheck // ExitOnError
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return fmt.Errorf("healthcheck: usage: p3 healthcheck <url>")
	}
	return healthcheckWithClient(&http.Client{Timeout: *timeout}, fs.Arg(0))
}

func healthcheckWithClient(c *http.Client, url string) error {
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: status %d", resp.StatusCode)
	}
	return nil
}

// migrate applies pending migrations. The URL comes from -database-url or
// DATABASE_URL. Concurrent runs are safe (advisory lock).
func migrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	url := fs.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL URL (default $DATABASE_URL)")
	timeout := fs.Duration("timeout", 2*time.Minute, "overall timeout")
	fs.Parse(args) //nolint:errcheck // ExitOnError
	if *url == "" {
		return fmt.Errorf("migrate: no database URL (-database-url or DATABASE_URL)")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	db, err := postgres.Open(ctx, *url, 2)
	if err != nil {
		return err
	}
	defer db.Close()
	applied, err := postgres.Migrate(ctx, db, migrations.FS)
	for _, name := range applied {
		fmt.Println("applied", name)
	}
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		fmt.Println("schema up to date")
	}
	return nil
}
