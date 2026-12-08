package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khayode/email-platform/internal/delivery"
)

func main() {
	campaignID := flag.String("campaign", "", "campaign UUID to recover")
	limit := flag.Int("limit", 1000, "maximum stuck jobs to select")
	perDay := flag.Int("per-day", 1000, "maximum jobs made due in each 24-hour bucket")
	execute := flag.Bool("execute", false, "perform the recovery (default is dry-run)")
	flag.Parse()

	if strings.TrimSpace(*campaignID) == "" {
		exitError("--campaign is required")
	}
	if flag.NArg() != 0 {
		exitError("unexpected positional arguments")
	}
	if strings.ToLower(strings.TrimSpace(os.Getenv("CAMPAIGN_TRANSPORT"))) != "kumomta" {
		exitError("CAMPAIGN_TRANSPORT must be kumomta")
	}
	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if databaseURL == "" {
		exitError("DATABASE_URL is required")
	}
	timeout, err := envDuration("KUMOMTA_IN_FLIGHT_TIMEOUT", 30*time.Minute)
	if err != nil {
		exitError(err.Error())
	}
	if timeout <= 0 {
		exitError("KUMOMTA_IN_FLIGHT_TIMEOUT must be positive")
	}
	if *limit < 1 || *perDay < 1 {
		exitError("--limit and --per-day must be positive")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		exitError("could not configure the database connection")
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		exitError("could not connect to the database")
	}

	if *execute {
		if err := checkEgressGate(ctx, pool); err != nil {
			exitError(err.Error())
		}
		changed, err := delivery.RequeueStuckKumoSubmissions(
			ctx, pool, *campaignID, timeout, *limit, *perDay,
		)
		if err != nil {
			exitError("requeue failed; no counts or recipient data were printed")
		}
		fmt.Printf("mode=execute changed=%d limit=%d per_day=%d timeout=%s\n",
			changed, *limit, *perDay, timeout)
		return
	}

	selected, err := delivery.CountStuckKumoSubmissions(ctx, pool, *campaignID, timeout, *limit)
	if err != nil {
		exitError("dry-run count failed; no counts or recipient data were printed")
	}
	fmt.Printf("mode=dry-run eligible=%d limit=%d per_day=%d timeout=%s\n",
		selected, *limit, *perDay, timeout)
}

func checkEgressGate(ctx context.Context, pool *pgxpool.Pool) error {
	enabled, err := strconv.ParseBool(envOr("DELIVERY_EGRESS_GATE_ENABLED", "true"))
	if err != nil {
		return errors.New("DELIVERY_EGRESS_GATE_ENABLED must be true or false")
	}
	if !enabled {
		return nil
	}
	interval, err := envDuration("DELIVERY_EGRESS_CHECK_INTERVAL", 15*time.Minute)
	if err != nil || interval <= 0 {
		return errors.New("DELIVERY_EGRESS_CHECK_INTERVAL must be a positive duration")
	}

	var ipv4Status string
	var checkedAt *time.Time
	err = pool.QueryRow(ctx, `
		SELECT ipv4_status, ipv4_checked_at
		FROM delivery_egress_health
		WHERE id = 1::smallint
	`).Scan(&ipv4Status, &checkedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("could not read outbound egress gate; no jobs changed")
	}
	if checkedAt == nil || time.Since(*checkedAt) > 3*interval {
		return nil
	}
	if ipv4Status == "blocked" {
		return errors.New("outbound KumoMTA egress gate is blocked; no jobs changed")
	}
	return nil
}

func envDuration(name string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration: %w", name, err)
	}
	return duration, nil
}

func envOr(name, fallback string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	return value
}

func exitError(message string) {
	fmt.Fprintln(os.Stderr, message)
	os.Exit(2)
}
