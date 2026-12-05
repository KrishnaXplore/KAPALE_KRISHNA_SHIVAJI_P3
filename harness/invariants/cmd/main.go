// Command invariants runs the Phase 8 §2 read-only REPEATABLE READ invariant
// checker against PostgreSQL.
//
//	go run ./harness/invariants/cmd -database-url URL [-replay 200|all]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"p3/harness/invariants"
	"p3/internal/postgres"
)

func main() {
	dbURL := flag.String("database-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL")
	replay := flag.String("replay", "200", "number of quotes to replay, or \"all\"")
	flag.Parse()

	if *dbURL == "" {
		fmt.Fprintln(os.Stderr, "invariants: -database-url (or DATABASE_URL) is required")
		os.Exit(2)
	}
	replayLimit, err := invariants.ParseReplayFlag(*replay)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invariants: %v\n", err)
		os.Exit(2)
	}

	ctx := context.Background()
	db, err := postgres.Open(ctx, *dbURL, 4)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invariants: connect: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	rep, err := invariants.Check(ctx, db, invariants.Options{ReplayLimit: replayLimit})
	if err != nil {
		fmt.Fprintf(os.Stderr, "invariants: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("invariants: quotes=%d replays=%d orders=%d claims=%d refunds=%d visits=%d ops=%d versions=%d violations=%d\n",
		rep.QuotesChecked, rep.ReplaysChecked, rep.OrdersChecked, rep.ClaimsChecked,
		rep.RefundsChecked, rep.VisitsChecked, rep.OpsChecked, rep.VersionsChecked, len(rep.Violations))
	for _, v := range rep.Violations {
		fmt.Println("VIOLATION:", v.String())
	}
	if len(rep.Violations) > 0 {
		os.Exit(1)
	}
}
