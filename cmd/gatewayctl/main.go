// Command gatewayctl administers the gateway's database: schema migrations,
// clients, API keys and usage.
//
// Usage:
//
//	gatewayctl [-database-url URL] migrate
//	gatewayctl [-database-url URL] create-client NAME   # client + first key
//	gatewayctl [-database-url URL] create-key CLIENT    # another key
//	gatewayctl [-database-url URL] revoke-key KEY_ID
//	gatewayctl [-database-url URL] set-budget CLIENT USD|none
//	gatewayctl [-database-url URL] usage [-since 24h] CLIENT
//
// The database URL defaults to $DATABASE_URL. A new key is printed once and
// never stored in clear; lose it and you create another.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/elsant/llm-gateway/internal/auth"
	"github.com/elsant/llm-gateway/internal/pricing"
	"github.com/elsant/llm-gateway/internal/store"
)

const usageText = `usage: gatewayctl [-database-url URL] <command> [args]

commands:
  migrate               apply database migrations
  create-client NAME    create a client and its first API key
  create-key CLIENT     create another API key for CLIENT
  revoke-key KEY_ID     revoke an API key
  set-budget CLIENT USD|none
                        cap CLIENT's spend per calendar month (UTC), e.g. 25.50
  usage [-since 24h] CLIENT
                        requests, tokens and cost of CLIENT
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gatewayctl", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dbURL := fs.String("database-url", getenv("DATABASE_URL"), "Postgres URL")
	if err := fs.Parse(args); err != nil || fs.NArg() == 0 {
		fmt.Fprint(stderr, usageText)
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *dbURL == "" {
		fmt.Fprintln(stderr, "error: -database-url or DATABASE_URL is required")
		return 2
	}

	st, err := store.Open(ctx, *dbURL)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	defer st.Close()

	cmd, rest := fs.Arg(0), fs.Args()[1:]
	if err := dispatch(ctx, st, cmd, rest, stdout); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprint(stderr, usageText)
			return 2
		}
		return 1
	}
	return 0
}

type usageError string

func (e usageError) Error() string { return string(e) }

func dispatch(ctx context.Context, st *store.Store, cmd string, args []string, stdout io.Writer) error {
	switch cmd {
	case "migrate":
		if err := st.Migrate(ctx); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "migrations applied")
		return nil

	case "create-client":
		if len(args) != 1 {
			return usageError("create-client takes one NAME")
		}
		key := auth.NewKey()
		c, k, err := st.CreateClientWithKey(ctx, args[0], key.Display, key.Hash)
		if errors.Is(err, store.ErrExists) {
			return fmt.Errorf("client %q already exists; use create-key for another key", args[0])
		}
		if err != nil {
			return err
		}
		printKey(stdout, c.Name, k.ID, key.Plain)
		return nil

	case "create-key":
		if len(args) != 1 {
			return usageError("create-key takes one CLIENT name")
		}
		c, err := st.ClientByName(ctx, args[0])
		if err != nil {
			return clientErr(args[0], err)
		}
		key := auth.NewKey()
		k, err := st.CreateAPIKey(ctx, c.ID, key.Display, key.Hash)
		if err != nil {
			return err
		}
		printKey(stdout, c.Name, k.ID, key.Plain)
		return nil

	case "revoke-key":
		if len(args) != 1 {
			return usageError("revoke-key takes one KEY_ID")
		}
		id, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil {
			return usageError("KEY_ID must be a number, got " + strconv.Quote(args[0]))
		}
		if err := st.RevokeAPIKey(ctx, id); errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("no active key with id %d", id)
		} else if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "key %d revoked\n", id)
		return nil

	case "set-budget":
		if len(args) != 2 {
			return usageError("set-budget takes CLIENT and an amount in USD, or none")
		}
		var budget sql.Null[int64]
		if args[1] != "none" {
			micro, err := pricing.ParseUSD(args[1])
			if err != nil {
				return usageError("budget: " + err.Error())
			}
			budget = sql.Null[int64]{V: micro, Valid: true}
		}
		if err := st.SetMonthlyBudget(ctx, args[0], budget); err != nil {
			return clientErr(args[0], err)
		}
		if budget.Valid {
			fmt.Fprintf(stdout, "client %s: monthly budget %s\n", args[0], pricing.FormatUSD(budget.V))
		} else {
			fmt.Fprintf(stdout, "client %s: no monthly budget\n", args[0])
		}
		return nil

	case "usage":
		fs := flag.NewFlagSet("usage", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		since := fs.Duration("since", 24*time.Hour, "period to sum, back from now")
		if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
			return usageError("usage takes [-since DURATION] CLIENT")
		}
		c, err := st.ClientByName(ctx, fs.Arg(0))
		if err != nil {
			return clientErr(fs.Arg(0), err)
		}
		u, err := st.ClientUsage(ctx, c.ID, time.Now().Add(-*since))
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "client %s, last %s:\n  requests      %d\n  input tokens  %d\n  output tokens %d\n  cost          %s\n",
			c.Name, *since, u.Requests, u.InputTokens, u.OutputTokens, pricing.FormatUSD(u.CostMicroUSD))
		if c.MonthlyBudget.Valid {
			now := time.Now().UTC()
			month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
			spent, err := st.ClientSpend(ctx, c.ID, month)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "  budget        %s per month, %s spent since %s\n",
				pricing.FormatUSD(c.MonthlyBudget.V), pricing.FormatUSD(spent), month.Format("2006-01-02"))
		}
		return nil

	default:
		return usageError("unknown command " + strconv.Quote(cmd))
	}
}

func clientErr(name string, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("no client %q", name)
	}
	return err
}

func printKey(w io.Writer, client string, keyID int64, plain string) {
	fmt.Fprintf(w, "client %s, key id %d:\n\n  %s\n\nStore it now: it is not kept and can't be shown again.\n", client, keyID, plain)
}
