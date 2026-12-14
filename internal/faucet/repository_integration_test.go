package faucet

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
	"github.com/jackc/pgx/v4/pgxpool"
)

// Use a disposable database with CREATE permission. Every connection in
// this pool sees only the schema created for this test and pg_catalog.
func testPGPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testPGPoolWithIsolation(t, "")
}

func testPGPoolWithIsolation(t *testing.T, isolation string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("FAUCET_TEST_DSN")
	if dsn == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("CI requires FAUCET_TEST_DSN")
		}
		t.Skip("set FAUCET_TEST_DSN to run PostgreSQL integration tests")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid FAUCET_TEST_DSN")
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("faucet_test_%x", id)
	config.ConnConfig.RuntimeParams["search_path"] = schema
	if isolation != "" {
		config.ConnConfig.RuntimeParams["default_transaction_isolation"] = isolation
		config.MaxConns = max(3, config.MaxConns)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.ConnectConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := pool.Exec(ctx, "drop schema "+schema+" cascade"); err != nil {
			t.Errorf("remove test schema: %v", err)
		}
	})

	ddl, err := os.ReadFile("../../migrations/tables.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		t.Fatalf("apply migrations/tables.sql: %v", err)
	}
	return pool
}

// Exercise the production reservation race with the usual session isolation
// and with a snapshot that would otherwise predate the advisory lock wait.
func TestIntegrationReserveDispense_ConcurrentSameAddressAndIP(t *testing.T) {
	for _, level := range []string{"read committed", "repeatable read"} {
		t.Run(level, func(t *testing.T) {
			checkConcurrentDispenses(t, testPGPoolWithIsolation(t, level))
		})
	}
}

func checkConcurrentDispenses(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	validAddr := validTestnetAddress(t)
	repo := NewPGRepository(pool)
	wallet := &fakeWallet{sendResp: successResponse(99)}
	svc := &Service{
		Repo:   repo,
		Wallet: wallet,
		Clock:  RealClock{},
		Config: Config{DispenseAmount: 1000000, RateLimitWindow: time.Hour},
	}

	// Start with two or more transactions waiting for the same key.
	// Otherwise a cold pool can serialize the test before the lock is hit.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	gate, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer gate.Rollback(context.Background()) // also release on setup failure
	const ip = "203.0.113.42"
	if _, err := gate.Exec(ctx, "select pg_advisory_xact_lock(hashtext($1))", min(validAddr, ip)); err != nil {
		t.Fatal(err)
	}

	const n = 20
	results := make([]Result, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i] = svc.Dispense(ctx, validAddr, ip)
		}(i)
	}
	for {
		var waiting bool
		err = gate.QueryRow(ctx, `select count(*) >= 2 from pg_locks where locktype='advisory'
            and not granted and pg_backend_pid() = any(pg_blocking_pids(pid))`).Scan(&waiting)
		if err != nil || waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		t.Errorf("waiting for concurrent sessions: %v", err)
	}
	released := time.Now().Truncate(time.Microsecond)
	if err := gate.Rollback(context.Background()); err != nil {
		t.Errorf("unlock: %v", err)
	}
	wg.Wait()

	var successes, rateLimited, other int
	for _, r := range results {
		switch r.Outcome {
		case OutcomeSuccess:
			successes++
		case OutcomeRateLimited:
			rateLimited++
		default:
			other++
			t.Errorf("unexpected Outcome %v (err=%v) among %d concurrent real-Postgres calls", r.Outcome, r.Err, n)
		}
	}
	if successes != 1 {
		t.Errorf("got %d OutcomeSuccess results across %d concurrent real-Postgres calls, want exactly 1", successes, n)
	}
	if rateLimited != n-1 {
		t.Errorf("got %d OutcomeRateLimited results, want exactly %d", rateLimited, n-1)
	}
	if other != 0 {
		t.Errorf("got %d unexpected (non-success/non-rate-limited) outcomes, want 0", other)
	}
	if len(wallet.sentRecipients) != 1 {
		t.Errorf("wallet.SendTransactions called %d times, want exactly 1 (only the winning reservation should ever reach the wallet)", len(wallet.sentRecipients))
	}

	var createdAt time.Time
	var success bool
	var count int
	err = pool.QueryRow(t.Context(), "select created_at, success, count(*) over () from dispenses where address = $1", validAddr).Scan(&createdAt, &success, &count)
	if err != nil || count != 1 || !success || createdAt.Before(released) {
		t.Fatalf("expected one success stamped after lock release %v, got count=%d success=%t created=%v err=%v", released, count, success, createdAt, err)
	}
}

func TestIntegrationReserveDispense_RejectionAllowsImmediateRetry(t *testing.T) {
	pool := testPGPool(t)
	addr := validTestnetAddress(t)
	wallet := &fakeWallet{sendResp: &tari_generated.TransferResponse{Results: []*tari_generated.TransferResult{
		{Address: addr, FailureMessage: "insufficient funds"},
	}}}
	svc := &Service{
		Repo: NewPGRepository(pool), Wallet: wallet,
		Config: Config{DispenseAmount: 1_000_000, RateLimitWindow: time.Hour},
	}
	if first := svc.Dispense(t.Context(), addr, "203.0.113.99"); first.Outcome != OutcomeError {
		t.Fatalf("expected definite rejection, got %+v", first)
	}
	wallet.sendResp = successResponse(1)
	if next := svc.Dispense(t.Context(), addr, "203.0.113.99"); next.Outcome != OutcomeSuccess || len(wallet.sentRecipients) != 2 {
		t.Fatalf("expected retry after rejection, got %+v", next)
	}
}

// A fast database error is a failure too, even if both callers return
// before the deadline. Each pair must win at least one reservation.
func TestIntegrationReserveDispense_NoDeadlockWithSwappedAddressIPRoles(t *testing.T) {
	repo := NewPGRepository(testPGPool(t))
	x, y := validTestnetAddress(t), validTestnetAddress(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, pair := range [][2]string{{x, y}, {y, x}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc := Service{Repo: repo, Wallet: &fakeWallet{sendResp: successResponse(1)},
				Config: Config{DispenseAmount: 1_000_000, RateLimitWindow: time.Millisecond}}
			successes := 0
			for i := 0; i < 100; i++ {
				result := svc.Dispense(ctx, pair[0], pair[1])
				switch result.Outcome {
				case OutcomeSuccess:
					successes++
				case OutcomeRateLimited:
				default:
					t.Errorf("iteration %d failed: %+v", i, result)
					return
				}
			}
			if successes == 0 {
				t.Error("no successful reservation for swapped pair")
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
}

type disconnectWallet struct {
	*fakeWallet
	cancel context.CancelFunc
}

func (w *disconnectWallet) SendTransactions(ctx context.Context, recipients []*tari_generated.PaymentRecipient, singleTx bool) (*tari_generated.TransferResponse, error) {
	resp, err := w.fakeWallet.SendTransactions(ctx, recipients, singleTx)
	w.cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return resp, err
}

func TestIntegrationFinalizeAfterDisconnect(t *testing.T) {
	pool := testPGPool(t)
	repo := NewPGRepository(pool)
	if err := repo.FinalizeDispense(t.Context(), -1, true, "", 1); err == nil {
		t.Fatal("finalizing an absent row succeeded")
	}
	for i, txID := range []uint64{0, math.MaxUint64} {
		req, cancel := context.WithCancel(t.Context())
		wallet := &disconnectWallet{fakeWallet: &fakeWallet{sendResp: successResponse(txID)}, cancel: cancel}
		svc := Service{Repo: repo, Wallet: wallet,
			Config: Config{DispenseAmount: 1_500_001, RateLimitWindow: time.Hour}}
		addr := validTestnetAddress(t)
		got := svc.Dispense(req, addr, fmt.Sprintf("192.0.2.%d", i+1))
		disconnected := req.Err() != nil
		cancel()
		if !disconnected || got.Outcome != OutcomeSuccess || got.TxID != txID {
			t.Fatalf("expected wallet acceptance across disconnect, got %+v", got)
		}
		var id int64
		var stored string
		err := pool.QueryRow(t.Context(), "select id, tx_id::text from dispenses where address=$1 and success and amount=$2", addr, got.Amount).Scan(&id, &stored)
		if err != nil || stored != strconv.FormatUint(txID, 10) {
			t.Fatalf("stored transaction %q, want %d, err=%v", stored, txID, err)
		}
		if err := repo.FinalizeDispense(t.Context(), id, false, "late rejection", 0); err == nil {
			t.Fatal("double finalization overwrote wallet acceptance")
		}
	}
}

type failAuditUpdate struct{ Repository }

func (r failAuditUpdate) FinalizeDispense(context.Context, int64, bool, string, uint64) error {
	return errors.New("audit write failed")
}

// Rebuild the service from the database after a lost reply or failed
// audit update. No in-memory state is available to prevent a second send.
func TestIntegrationUnresolvedTransferSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wallet     *fakeWallet
		writeFails bool
	}{
		{"deadline", &fakeWallet{sendErr: context.DeadlineExceeded}, false},
		{"missing reply", &fakeWallet{}, false},
		{"accepted but update failed", &fakeWallet{sendResp: successResponse(math.MaxUint64)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := testPGPool(t)
			addr, other := validTestnetAddress(t), validTestnetAddress(t)
			const ip, otherIP = "192.0.2.30", "192.0.2.31"
			clock := &fakeClock{now: time.Now().UTC().Truncate(time.Microsecond)}
			cfg := Config{DispenseAmount: 1_000_000, RateLimitWindow: time.Hour}
			svc := Service{Repo: NewPGRepository(pool), Wallet: tc.wallet, Clock: clock, Config: cfg}
			if tc.writeFails {
				svc.Repo = failAuditUpdate{svc.Repo}
			}
			first := svc.Dispense(ctx, addr, ip)
			if first.Outcome != OutcomePending || first.Err == nil || len(tc.wallet.sentRecipients) != 1 {
				t.Fatalf("expected one unresolved request, got %+v", first)
			}
			if tc.writeFails && first.TxID != math.MaxUint64 {
				t.Fatal("lost wallet transaction ID after failed audit write")
			}
			var id int64
			err := pool.QueryRow(ctx, "select id from dispenses where address=$1 and ip=$2 and not success and error is null and tx_id is null", addr, ip).Scan(&id)
			if err != nil {
				t.Fatalf("pending reservation missing: %v", err)
			}
			clock.now = clock.now.Add(24 * time.Hour)
			repo := NewPGRepository(pool)
			nextWallet := &fakeWallet{sendResp: successResponse(42)}
			restarted := Service{Repo: repo, Wallet: nextWallet, Clock: clock, Config: cfg}
			for _, pair := range [][2]string{{addr, ip}, {addr, otherIP}, {other, ip}} {
				got := restarted.Dispense(ctx, pair[0], pair[1])
				if got.Outcome != OutcomeRateLimited || !got.RetryAfter.IsZero() || len(nextWallet.sentRecipients) != 0 {
					t.Fatalf("retry should be held for reconciliation: %+v", got)
				}
			}
			if got := restarted.Dispense(ctx, other, otherIP); got.Outcome != OutcomeSuccess {
				t.Fatalf("unrelated request blocked: %+v", got)
			}
			// Manual resolution requires external wallet evidence. Simulate
			// each decision here and never resend during reconciliation.
			reason := "verified no transfer"
			if tc.writeFails {
				reason = ""
			}
			if err := repo.FinalizeDispense(ctx, id, false, "", 0); err == nil {
				t.Fatal("an empty rejection reason released the hold")
			}
			if err := repo.FinalizeDispense(ctx, id, tc.writeFails, reason, first.TxID); err != nil {
				t.Fatal(err)
			}
			if len(nextWallet.sentRecipients) != 1 {
				t.Fatal("reconciliation unexpectedly sent a payment")
			}
			if got := restarted.Dispense(ctx, addr, ip); got.Outcome != OutcomeSuccess {
				t.Fatalf("resolved old reservation still blocked: %+v", got)
			}
		})
	}
}

func TestIntegrationRateLimitExpiry(t *testing.T) {
	repo := NewPGRepository(testPGPool(t))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: base}
	wallet := &fakeWallet{sendResp: successResponse(1)}
	svc := Service{Repo: repo, Wallet: wallet, Clock: clock, Config: Config{DispenseAmount: 1_000_000, RateLimitWindow: time.Hour}}
	addr := validTestnetAddress(t)
	const ip = "192.0.2.90"
	if first := svc.Dispense(t.Context(), addr, ip); first.Outcome != OutcomeSuccess {
		t.Fatalf("first payment: %+v", first)
	}
	clock.now = base.Add(time.Hour - time.Microsecond)
	blocked := svc.Dispense(t.Context(), addr, ip)
	if blocked.Outcome != OutcomeRateLimited || !blocked.RetryAfter.Equal(base.Add(time.Hour)) || len(wallet.sentRecipients) != 1 {
		t.Fatalf("missing or incorrect retry time: %+v", blocked)
	}
	clock.now = blocked.RetryAfter
	if got := svc.Dispense(t.Context(), addr, ip); got.Outcome != OutcomeSuccess || len(wallet.sentRecipients) != 2 {
		t.Fatalf("expected a new payment at the stated retry time: %+v", got)
	}
}
