package faucet

import (
	"context"
	"sync"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
	"github.com/sirupsen/logrus"
)

const statusPollTimeout = 5 * time.Second

// One completed poll. Readers see both results together, including when
// only one RPC succeeded. Age starts when the poll began.
type statusSnapshot struct {
	balance    uint64
	balanceOK  bool
	walletUp   bool
	walletUpOK bool
	polledAt   time.Time
	interval   time.Duration
}

// StatusCache lets the index and health handlers read wallet status
// without waiting for a wallet RPC. It never caches transfers.
type StatusCache struct {
	mu         sync.RWMutex
	snapshot   statusSnapshot
	generation uint64
	clock      Clock
	Logger     *logrus.Logger
}

// NewStatusCache starts with both values unavailable.
func NewStatusCache() *StatusCache {
	return &StatusCache{}
}

func (c *StatusCache) now() time.Time {
	if c.clock == nil {
		return time.Now()
	}
	return c.clock.Now()
}

// Get expires both values after two polling intervals without a refresh.
// The flags distinguish a missing reading from a zero balance or an
// offline wallet.
func (c *StatusCache) Get() (balance uint64, balanceOK bool, walletUp bool, walletUpOK bool) {
	c.mu.RLock()
	s := c.snapshot
	c.mu.RUnlock()
	if s.interval <= 0 {
		return 0, false, false, false
	}
	age := c.now().Sub(s.polledAt)
	// Divide the age to avoid overflowing twice a user-supplied interval.
	if age < 0 || age/2 >= s.interval {
		return 0, false, false, false
	}
	return s.balance, s.balanceOK, s.walletUp, s.walletUpOK
}

func (c *StatusCache) logger() *logrus.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return logrus.StandardLogger()
}

// refresh gives both RPCs the full deadline. Join the balance read before
// returning so a slow wallet cannot accumulate background work on each tick.
func (c *StatusCache) refresh(ctx context.Context, wallet WalletClient, interval time.Duration) {
	c.mu.Lock()
	c.generation++
	generation := c.generation
	c.mu.Unlock()

	next := statusSnapshot{polledAt: c.now(), interval: interval}
	pollCtx, cancel := context.WithTimeout(ctx, min(interval, statusPollTimeout))
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bal, err := wallet.GetBalances(pollCtx)
		if err == nil {
			err = pollCtx.Err()
		}
		switch {
		case err != nil:
			c.logger().WithError(err).Warn("statuscache: wallet balance unavailable")
		case bal == nil:
			c.logger().Warn("statuscache: wallet balance poll returned no response")
		default:
			next.balance = bal.GetAvailableBalance()
			next.balanceOK = true
		}
	}()

	conn, err := wallet.GetWalletConnectivity(pollCtx)
	if err == nil {
		err = pollCtx.Err()
	}
	switch {
	case err != nil:
		c.logger().WithError(err).Warn("statuscache: wallet connectivity unavailable")
	case conn == nil:
		c.logger().Warn("statuscache: wallet connectivity poll returned no response")
	default:
		next.walletUp = conn.GetStatus() == tari_generated.CheckConnectivityResponse_Online
		next.walletUpOK = true
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() == nil && generation == c.generation {
		c.snapshot = next
	}
}

// StartPolling refreshes immediately, then on each tick until ctx is
// cancelled. Run it in a goroutine. Each poll has at most five seconds
// or one interval, whichever is shorter.
func (c *StatusCache) StartPolling(ctx context.Context, wallet WalletClient, interval time.Duration) {
	if interval <= 0 {
		c.logger().Error("statuscache: polling interval must be positive")
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		c.refresh(ctx, wallet, interval)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
