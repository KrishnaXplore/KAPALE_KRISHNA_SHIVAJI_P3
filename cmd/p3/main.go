// Command p3 is the single service binary: `p3 migrate` applies the
// database migrations; `p3 gateway` and `p3 replica` arrive with their
// phases (docs/PHASES.md).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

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
	case "gateway", "replica":
		err = fmt.Errorf("%s is not implemented yet (Phase 6)", os.Args[1])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "p3:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: p3 migrate [-database-url URL] | p3 gateway | p3 replica")
	os.Exit(2)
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
