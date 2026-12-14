package faucet

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
	"github.com/Jagtech-Services/go-tari-lib/v3/address"
	"github.com/sirupsen/logrus"
)

// Outcome classifies the result of a Dispense call so handlers can render
// an appropriate response without inspecting error strings.
type Outcome int

const (
	// OutcomeSuccess means the wallet accepted the transfer.
	OutcomeSuccess Outcome = iota
	// OutcomeInvalidAddress means the submitted address failed
	// address.Parse validation.
	OutcomeInvalidAddress
	// OutcomeRateLimited covers both a recent success and an unresolved request.
	OutcomeRateLimited
	// OutcomeError means something else went wrong (DB or wallet GRPC
	// failure) -- the request should still get a clean error, not a 500.
	OutcomeError
	// OutcomePending means that retrying could send a second payment.
	OutcomePending
)

// Result is the outcome of a single Dispense call.
type Result struct {
	Outcome          Outcome
	RetryAfter       time.Time // zero while a matching reservation is unresolved
	Err              error
	TxID             uint64
	Amount           uint64 // microMinotari chosen once for this request
	BroadcastPending bool   // wallet accepted the transfer but has not confirmed broadcast
}

// Config holds Service's tunables, all of which are wired from main.go's
// flags.
type Config struct {
	DispenseAmount  uint64
	RateLimitWindow time.Duration

	// MaxDispenseAmount, when set greater than DispenseAmount, opts the
	// deployment into dispensing a random amount in the inclusive
	// range [DispenseAmount, MaxDispenseAmount] (quantized to whole
	// tokens -- see chooseDispenseAmount) instead of always the exact
	// DispenseAmount. Zero (the default) or any value <=
	// DispenseAmount means the feature is off -- DispenseAmount's
	// fixed-amount behavior is unchanged, byte-for-byte, and the
	// randomizer is never invoked. This is what today's testnet
	// deployment exercises, since it only ever sets -dispense-amount.
	MaxDispenseAmount uint64

	// Ticker is the exact display word used for user-facing branding
	// text (e.g. "tXTM" on testnet, "XTM" on mainnet). It's taken
	// verbatim from -ticker with no validation against a fixed set of
	// known values -- the same binary must be able to display whatever
	// ticker string a future network needs without a code change.
	Ticker string

	// NetworkLabel is the exact display word used alongside Ticker in
	// user-facing branding text (e.g. "Testnet" or "Mainnet"). Like
	// Ticker, it's taken verbatim from -network-label with no
	// validation against a fixed set of known values -- there's no
	// hardcoded testnet/mainnet enum, just whatever label string is
	// configured.
	NetworkLabel string

	// NetworkNickname is an optional display word used in parentheses
	// after NetworkLabel in the intro paragraph (e.g. "Esme" for
	// Esmeralda testnet). Taken verbatim from -network-nickname with no
	// validation against a fixed set of known values. Empty string means
	// no nickname display -- the parenthetical is omitted entirely from
	// the intro paragraph, allowing the same binary to serve networks
	// with and without a nickname.
	NetworkNickname string

	// TurnstileEnabled turns on server-side Cloudflare Turnstile CAPTCHA
	// verification for /request. Off by default (zero value) so existing
	// deployments are unaffected unless explicitly enabled via -turnstile-enabled.
	TurnstileEnabled bool

	// TurnstileSiteKey is the Cloudflare Turnstile site key rendered into the
	// request form's widget when TurnstileEnabled is true. Only meaningful when
	// TurnstileEnabled is true.
	TurnstileSiteKey string

	// TurnstileSecretKey is the Cloudflare Turnstile secret key used to verify
	// submitted tokens against Cloudflare's siteverify endpoint. Only meaningful
	// when TurnstileEnabled is true. Never logged.
	TurnstileSecretKey string
}

// AmountRandomizer is the narrow randomness source chooseDispenseAmount
// depends on, so tests can inject deterministic values instead of racing
// real randomness.
type AmountRandomizer interface {
	// IntRange returns a value uniformly distributed over the inclusive
	// range [min, max]. Implementations must handle min == max (only one
	// possible value) without panicking.
	IntRange(min, max int64) int64
}

// cryptoRandAmountRandomizer is the production AmountRandomizer, backed
// by crypto/rand rather than math/rand -- dispense amounts are a
// user-facing, financial value, so there's no reason to accept even the
// small predictability risk of a PRNG seeded from wall-clock time.
type cryptoRandAmountRandomizer struct{}

// IntRange implements AmountRandomizer via crypto/rand.Int. min == max
// returns min directly without consulting crypto/rand at all, since
// big.NewInt(0) as an upper bound would be a degenerate (and, per
// crypto/rand.Int's docs, invalid/panicking) call.
func (cryptoRandAmountRandomizer) IntRange(min, max int64) int64 {
	if min == max {
		return min
	}
	span := big.NewInt(max - min + 1)
	n, err := rand.Int(rand.Reader, span)
	if err != nil {
		// crypto/rand.Reader failing is a fatal platform-level problem
		// (entropy source unavailable) that every other crypto/rand
		// caller in this ecosystem would also be unable to recover
		// from meaningfully; falling back to the lower bound keeps
		// Dispense from ever sending more than the requested range
		// permits rather than panicking a live request.
		return min
	}
	return min + n.Int64()
}

// Service is the faucet's core business logic: address validation, rate
// limiting, and wallet dispensing. It depends only on the narrow
// Repository/WalletClient/Clock interfaces, so it can be fully unit tested
// without a live Postgres or wallet GRPC daemon.
type Service struct {
	Repo   Repository
	Wallet WalletClient
	Clock  Clock
	// Rand is the randomness source chooseDispenseAmount uses when the
	// random-range feature is on (see Config.MaxDispenseAmount). Nil
	// falls back to cryptoRandAmountRandomizer, mirroring how a nil
	// Clock falls back to time.Now() in now().
	Rand   AmountRandomizer
	Config Config
	Logger *logrus.Logger
}

// Dispense reserves both rate-limit keys before dispatching a single
// transfer. An inconclusive result leaves the reservation in place.
func (s *Service) Dispense(ctx context.Context, rawAddress, ip string) Result {
	logger := s.Logger
	if logger == nil {
		logger = logrus.StandardLogger()
	}

	addr, base58Addr, err := ValidateAddress(rawAddress)
	if err == nil && !addr.Features().Contains(address.FeatureOneSided) {
		err = errors.New("this faucet requires a one-sided payment address")
	}
	if err != nil {
		logger.WithFields(logrus.Fields{
			"address": rawAddress,
			"ip":      ip,
		}).Warn("faucet: rejected malformed address")
		return Result{Outcome: OutcomeInvalidAddress, Err: err}
	}

	// Choose once so the reserved, sent and displayed amounts agree.
	amount, err := s.chooseDispenseAmount()
	if err != nil {
		return Result{Outcome: OutcomeError, Err: err}
	}
	if err := ctx.Err(); err != nil {
		return Result{Outcome: OutcomeError, Err: err}
	}
	// Keep the request cancelable until it has a committed reservation.
	reserveCtx, cancelReserve := context.WithTimeout(ctx, 5*time.Second)
	reservation, err := s.Repo.ReserveDispense(reserveCtx, base58Addr, ip, amount, s.Config.RateLimitWindow, s.now)
	cancelReserve()
	if err != nil {
		logger.WithFields(logrus.Fields{
			"address": base58Addr,
			"ip":      ip,
			"error":   err,
		}).Warn("faucet: rate-limit reservation failed")
		return Result{Outcome: OutcomeError, Err: err, Amount: amount}
	}
	if reservation.RateLimited {
		if reservation.Pending {
			return Result{Outcome: OutcomeRateLimited}
		}
		retryAfter := reservation.LastSuccessAt.Add(s.Config.RateLimitWindow)
		logger.WithFields(logrus.Fields{
			"address":     base58Addr,
			"ip":          ip,
			"retry_after": retryAfter,
		}).Info("faucet: rate limited")
		return Result{Outcome: OutcomeRateLimited, RetryAfter: retryAfter}
	}

	// The committed reservation is the durable hold. Only a definitive
	// wallet result can clear it, even after the normal limit expires.
	log := logger.WithFields(logrus.Fields{"reservation_id": reservation.ID, "amount": amount})
	result := s.transfer(ctx, base58Addr, amount)
	result.Amount = amount
	if result.Outcome == OutcomePending {
		log.WithError(result.Err).Error("faucet: reconcile uncertain transfer before retry")
		return result
	}

	success := result.Outcome == OutcomeSuccess
	var reason string
	if result.Err != nil {
		reason = result.Err.Error()
	}

	// A disconnect after submission must not cancel the audit update.
	// Give this write its own budget even if the wallet used its full one.
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.Repo.FinalizeDispense(finalCtx, reservation.ID, success, reason, result.TxID); err != nil {
		log.WithFields(logrus.Fields{"wallet_accepted": success, "tx_id": result.TxID}).
			WithError(err).Error("faucet: failed to finalize reservation, reconcile before retry")
		result.Outcome = OutcomePending
		result.Err = fmt.Errorf("finalize dispense %d: %w", reservation.ID, err)
		return result
	}
	if success {
		log.WithFields(logrus.Fields{"tx_id": result.TxID, "broadcast_pending": result.BroadcastPending}).
			Info("faucet: wallet accepted dispense")
	} else {
		log.WithError(result.Err).Warn("faucet: dispense rejected")
	}
	return result
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock.Now()
}

// CurrentBalance returns a live wallet reading. HTTP handlers use StatusCache.
func (s *Service) CurrentBalance(ctx context.Context) (uint64, error) {
	resp, err := s.Wallet.GetBalances(ctx)
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, errors.New("wallet returned no balance response")
	}
	return resp.GetAvailableBalance(), nil
}

// HealthCheck probes both dependencies directly. The HTTP health handler
// instead reads the last fresh wallet connectivity observation.
func (s *Service) HealthCheck(ctx context.Context) error {
	if err := s.Repo.Ping(ctx); err != nil {
		return err
	}
	resp, err := s.Wallet.GetWalletConnectivity(ctx)
	if err != nil {
		return err
	}
	if resp == nil || resp.GetStatus() != tari_generated.CheckConnectivityResponse_Online {
		return errors.New("wallet GRPC connectivity is not online")
	}
	return nil
}
