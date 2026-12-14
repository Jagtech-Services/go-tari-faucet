package faucet

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v4"
	"github.com/jackc/pgx/v4/pgxpool"
)

// DispenseRecord is one row of the dispenses table -- an audit entry for a
// single dispense attempt, successful or not.
type DispenseRecord struct {
	ID        int64
	Address   string
	IP        string
	Amount    uint64
	Success   bool
	Error     string
	TxID      uint64
	CreatedAt time.Time
}

// Reservation identifies a new durable hold or a reason to refuse a send.
// A pending transfer has no safe retry time until it is reconciled.
type Reservation struct {
	ID            int64
	RateLimited   bool
	Pending       bool
	LastSuccessAt time.Time
}

type Repository interface {
	// ReserveDispense checks both keys and commits the hold before any wallet call.
	ReserveDispense(ctx context.Context, address, ip string, amount uint64, window time.Duration, currentTime func() time.Time) (Reservation, error)
	// FinalizeDispense records a definite acceptance or rejection only.
	FinalizeDispense(ctx context.Context, id int64, success bool, errMsg string, txID uint64) error
	Ping(ctx context.Context) error
}

// PGRepository is the production Repository, backed by a pgx connection
// pool (the same milieu.GetRawPGXPool() pool payoutDaemon's sql package
// uses, just wrapped behind the narrower Repository interface here).
type PGRepository struct {
	pool *pgxpool.Pool
}

// NewPGRepository builds a PGRepository around an already-connected pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

// ReserveDispense holds both transaction-scoped advisory locks until the
// reservation is committed. Lock the keys in the same order even if two
// callers swap address and IP. Never retain a lock across a wallet RPC.
func (r *PGRepository) ReserveDispense(ctx context.Context, address, ip string, amount uint64, window time.Duration, currentTime func() time.Time) (Reservation, error) {
	// The lookup must see the previous lock holder's commit. A session
	// default of REPEATABLE READ would freeze the snapshot before the wait.
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Reservation{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	first, second := address, ip
	if first > second {
		first, second = second, first
	}
	if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtext($1))", first); err != nil {
		return Reservation{}, err
	}
	if second != first {
		if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtext($1))", second); err != nil {
			return Reservation{}, err
		}
	}

	// Start the window after the pool and lock waits.
	now := currentTime()
	since := now.Add(-window)

	// A success blocks for the configured window. An in-flight or unknown
	// transfer blocks until a definitive result is recorded, across restarts
	// and regardless of age. Prefer that hold to any timed limit.
	const lookupQuery = `
select created_at, not success as pending from dispenses
where (address = $1 or ip = $2)
  and ((success and created_at > $3) or (not success and error is null))
order by pending desc, created_at desc
limit 1`
	var last time.Time
	var pending bool
	scanErr := tx.QueryRow(ctx, lookupQuery, address, ip, since).Scan(&last, &pending)
	if scanErr != nil && !errors.Is(scanErr, pgx.ErrNoRows) {
		return Reservation{}, scanErr
	}
	if scanErr == nil {
		// Rate limited: commit (there's nothing to roll back -- this
		// transaction never wrote anything) purely to release the
		// advisory lock promptly rather than waiting on Rollback.
		if err := tx.Commit(ctx); err != nil {
			return Reservation{}, err
		}
		committed = true
		return Reservation{RateLimited: true, Pending: pending, LastSuccessAt: last}, nil
	}

	const insertQuery = `
insert into dispenses (address, ip, amount, success, error, created_at)
values ($1, $2, $3, false, null, $4)
returning id`
	var id int64
	if err := tx.QueryRow(ctx, insertQuery, address, ip, amount, now).Scan(&id); err != nil {
		return Reservation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Reservation{}, err
	}
	committed = true
	return Reservation{ID: id}, nil
}

// FinalizeDispense is a single transition out of the pending state.
// A concurrent reconciliation must never be silently overwritten.
func (r *PGRepository) FinalizeDispense(ctx context.Context, id int64, success bool, errMsg string, txID uint64) error {
	if !success && errMsg == "" {
		return errors.New("a rejected dispense requires a reason")
	}
	const query = `update dispenses set success = $2, error = $3, tx_id = $4::text::numeric
where id = $1 and not success and error is null`
	// Tari uses the entire unsigned 64-bit range. Never pass IDs through
	// a signed bigint or floating point conversion.
	tag, err := r.pool.Exec(ctx, query, id, success, errMsg, strconv.FormatUint(txID, 10))
	if err != nil {
		return fmt.Errorf("update dispense: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("dispense %d is missing or already resolved", id)
	}
	return nil
}

// Ping runs a trivial round-trip query against Postgres for /healthz.
func (r *PGRepository) Ping(ctx context.Context) error {
	var one int
	return r.pool.QueryRow(ctx, "select 1").Scan(&one)
}
