// Command sync-legacy keeps the tenant/department database in step with the old
// hospital/ward one until cutover (docs/adr/0007). One way only: the old database is read,
// never written. Usage:
//
//	SOURCE_DATABASE_URL=... DATABASE_URL=... [REDIS_URL=...] sync-legacy [--once] [--verify]
//
// Without flags it runs until stopped: a cheap pass every SYNC_INTERVAL (default 3s) and a
// full pass, which also finds what was deleted in the old database, every
// SYNC_RECONCILE_INTERVAL (default 2m). --once runs a single full pass and exits (the final
// sync at cutover). --verify compares the two databases and exits non-zero if they differ.
// SOURCE_DATABASE_URL falls back to LEGACY_DATABASE_URL, which import-legacy uses.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/efangly/smtrack-authentication/config"
	"github.com/efangly/smtrack-authentication/internal/adapters/driven/cache"
	"github.com/efangly/smtrack-authentication/internal/adapters/driven/database"
	"github.com/efangly/smtrack-authentication/internal/legacyimport"
	"github.com/efangly/smtrack-authentication/pkg/logger"
)

func main() {
	once := flag.Bool("once", false, "run one full pass and exit")
	verify := flag.Bool("verify", false, "compare the two databases instead of syncing")
	flag.Parse()
	if err := run(*once, *verify); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(once, verify bool) error {
	logger.Init(os.Getenv("LOG_LEVEL"), "sync-legacy")
	oldURL := os.Getenv("SOURCE_DATABASE_URL")
	if oldURL == "" {
		oldURL = os.Getenv("LEGACY_DATABASE_URL")
	}
	newURL := os.Getenv("DATABASE_URL")
	if oldURL == "" || newURL == "" {
		return fmt.Errorf("SOURCE_DATABASE_URL (or LEGACY_DATABASE_URL) and DATABASE_URL are required")
	}
	if oldURL == newURL {
		return fmt.Errorf("SOURCE_DATABASE_URL and DATABASE_URL must be different databases")
	}
	interval, err := duration("SYNC_INTERVAL", 3*time.Second)
	if err != nil {
		return err
	}
	reconcile, err := duration("SYNC_RECONCILE_INTERVAL", 2*time.Minute)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	old, err := sql.Open("pgx", oldURL)
	if err != nil {
		return fmt.Errorf("open source database: %w", err)
	}
	defer old.Close()
	dst, err := sql.Open("pgx", newURL)
	if err != nil {
		return fmt.Errorf("open new database: %w", err)
	}
	defer dst.Close()
	if err := database.Migrate(ctx, dst); err != nil {
		return err
	}

	if verify {
		rep, err := legacyimport.Verify(ctx, old, dst)
		if err != nil {
			return err
		}
		fmt.Printf("checked: %d tenants, %d departments, %d users, %d audit logs\n", rep.Tenants, rep.Departments, rep.Users, rep.AuditLogs)
		if len(rep.Problems) > 0 {
			fmt.Printf("%d problem(s):\n", len(rep.Problems))
			for _, p := range rep.Problems {
				fmt.Println(" -", p)
			}
			return fmt.Errorf("not clean")
		}
		fmt.Println("ok")
		return nil
	}

	// Redis is optional: without REDIS_URL cached listings expire on their own.
	opt := legacyimport.SyncOptions{}
	if url := os.Getenv("REDIS_URL"); url != "" {
		c, sessions := cache.NewRedisAdapter(&config.Config{RedisURL: url})
		opt.Cache, opt.Sessions = c, sessions
		if closer, ok := c.(io.Closer); ok {
			defer closer.Close()
		}
	}
	syncer := legacyimport.NewSyncer(old, dst, opt)

	if once {
		res, err := syncer.Cycle(ctx, true)
		if err != nil {
			return err
		}
		fmt.Printf("synced: %d created, %d updated, %d restored, %d deleted, %d purged, %d quarantined\n",
			res.Created, res.Updated, res.Restored, res.Deleted, res.Purged, res.Quarantined)
		if res.Quarantined > 0 {
			return fmt.Errorf("%d source row(s) could not be applied; see the sync_errors table", res.Quarantined)
		}
		return nil
	}
	logger.Info("sync-legacy started", "interval", interval.String(), "reconcile", reconcile.String())
	return syncer.Run(ctx, interval, reconcile)
}

func duration(name string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as 3s, got %q", name, v)
	}
	return d, nil
}
