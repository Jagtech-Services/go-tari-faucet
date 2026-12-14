package faucet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
)

// poll seeds a test cache with one immediate read at the default interval.
func (c *StatusCache) poll(wallet WalletClient) {
	c.refresh(context.Background(), wallet, 30*time.Second)
}

func TestStatusCache_Get_ZeroValueIsUnavailable(t *testing.T) {
	cache := NewStatusCache()
	balance, balanceOK, walletUp, walletUpOK := cache.Get()
	if balanceOK || walletUpOK {
		t.Fatalf("a never-polled StatusCache must report both values unavailable, got balanceOK=%v walletUpOK=%v", balanceOK, walletUpOK)
	}
	if balance != 0 || walletUp {
		t.Fatalf("a never-polled StatusCache should have zero balance and walletUp=false, got balance=%d walletUp=%v", balance, walletUp)
	}
}

func TestStatusCache_Poll_SeedsExpectedValuesOnSuccess(t *testing.T) {
	wallet := &fakeWallet{
		balanceResp: &tari_generated.GetBalanceResponse{AvailableBalance: 42},
		connectivity: &tari_generated.CheckConnectivityResponse{
			Status: tari_generated.CheckConnectivityResponse_Online,
		},
	}
	cache := NewStatusCache()

	cache.poll(wallet)

	balance, balanceOK, walletUp, walletUpOK := cache.Get()
	if !balanceOK {
		t.Fatal("balanceOK = false, want true after a successful poll")
	}
	if balance != 42 {
		t.Fatalf("balance = %d, want 42", balance)
	}
	if !walletUpOK {
		t.Fatal("walletUpOK = false, want true after a successful poll")
	}
	if !walletUp {
		t.Fatal("walletUp = false, want true when the wallet reports Online")
	}
}

func TestStatusCache_Poll_FailedPollMarksUnavailableWithoutPanicking(t *testing.T) {
	wallet := &fakeWallet{
		balanceErr:      errors.New("grpc: unavailable"),
		connectivityErr: errors.New("grpc: no connection"),
	}
	cache := NewStatusCache()

	// Must not panic or block, even though both calls fail.
	cache.poll(wallet)

	balance, balanceOK, walletUp, walletUpOK := cache.Get()
	if balanceOK {
		t.Fatal("balanceOK = true, want false after a failed balance poll")
	}
	if balance != 0 {
		t.Fatalf("balance = %d, want 0 on a failed poll", balance)
	}
	if walletUpOK {
		t.Fatal("walletUpOK = true, want false after a failed connectivity poll")
	}
	if walletUp {
		t.Fatal("walletUp = true, want false on a failed poll")
	}
}

func TestStatusCache_Poll_OfflineConnectivityIsNotWalletUp(t *testing.T) {
	wallet := &fakeWallet{
		balanceResp: &tari_generated.GetBalanceResponse{AvailableBalance: 7},
		connectivity: &tari_generated.CheckConnectivityResponse{
			Status: tari_generated.CheckConnectivityResponse_Offline,
		},
	}
	cache := NewStatusCache()

	cache.poll(wallet)

	_, _, walletUp, walletUpOK := cache.Get()
	if !walletUpOK {
		t.Fatal("walletUpOK = false, want true -- the connectivity call itself succeeded")
	}
	if walletUp {
		t.Fatal("walletUp = true, want false when the wallet reports Offline")
	}
}

func TestStatusCache_Poll_PartialFailureOnlyMarksThatHalfUnavailable(t *testing.T) {
	wallet := &fakeWallet{
		balanceErr: errors.New("grpc: unavailable"),
		connectivity: &tari_generated.CheckConnectivityResponse{
			Status: tari_generated.CheckConnectivityResponse_Online,
		},
	}
	cache := NewStatusCache()

	cache.poll(wallet)

	_, balanceOK, walletUp, walletUpOK := cache.Get()
	if balanceOK {
		t.Fatal("balanceOK = true, want false when the balance call failed")
	}
	if !walletUpOK || !walletUp {
		t.Fatal("connectivity should still be reported as up, independently of the failed balance call")
	}
}

func TestStatusCache_MissingConnectivityIsUnknown(t *testing.T) {
	cache := NewStatusCache()
	cache.poll(&fakeWallet{balanceResp: &tari_generated.GetBalanceResponse{AvailableBalance: 42}})
	if b, ok, up, known := cache.Get(); !ok || b != 42 || up || known {
		t.Fatalf("got (%d, %v, %v, %v), want only a valid balance", b, ok, up, known)
	}
}

// Simulate a slow RPC, including clients that return a value after cancellation.
type statusProbeWallet struct {
	*fakeWallet
	onBalance, onConnectivity func(context.Context)
}

func (w statusProbeWallet) GetBalances(ctx context.Context) (*tari_generated.GetBalanceResponse, error) {
	if w.onBalance != nil {
		w.onBalance(ctx)
	}
	return w.fakeWallet.GetBalances(ctx)
}

func (w statusProbeWallet) GetWalletConnectivity(ctx context.Context) (*tari_generated.CheckConnectivityResponse, error) {
	if w.onConnectivity != nil {
		w.onConnectivity(ctx)
	}
	return w.fakeWallet.GetWalletConnectivity(ctx)
}

func onlineWallet(balance uint64) *fakeWallet {
	return &fakeWallet{
		balanceResp:  &tari_generated.GetBalanceResponse{AvailableBalance: balance},
		connectivity: &tari_generated.CheckConnectivityResponse{Status: tari_generated.CheckConnectivityResponse_Online},
	}
}

func TestStatusCache_LongIntervalCapsBothRPCDeadlines(t *testing.T) {
	var cache StatusCache
	check := func(ctx context.Context) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
			t.Errorf("expected a deadline within five seconds, got %v", deadline)
		}
	}
	wallet := statusProbeWallet{onlineWallet(99), check, check}
	cache.refresh(context.Background(), wallet, time.Hour)
	if b, ok, up, known := cache.Get(); !ok || b != 99 || !up || !known {
		t.Fatalf("expected valid data, got (%d, %v, %v, %v)", b, ok, up, known)
	}
}

func TestStatusCache_BalanceTimeoutPreservesTimelyConnectivity(t *testing.T) {
	cache := NewStatusCache()
	cache.clock = &fakeClock{now: time.Now()}
	wallet := statusProbeWallet{
		fakeWallet: onlineWallet(99),
		onBalance: func(ctx context.Context) {
			<-ctx.Done()
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cache.refresh(ctx, wallet, 50*time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("wallet RPC ran past the poll deadline")
	}
	if b, ok, up, known := cache.Get(); ok || b != 0 || !up || !known {
		t.Fatalf("got (%d, %v, %v, %v), want only fresh connectivity", b, ok, up, known)
	}
}

func TestStatusCache_ConnectivityTimeoutClearsPreviousHealthyResult(t *testing.T) {
	cache := NewStatusCache()
	cache.clock = &fakeClock{now: time.Now()}
	cache.poll(onlineWallet(1))
	wallet := statusProbeWallet{
		fakeWallet: onlineWallet(2),
		onConnectivity: func(ctx context.Context) {
			<-ctx.Done()
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cache.refresh(ctx, wallet, 50*time.Millisecond)
	if b, ok, up, known := cache.Get(); !ok || b != 2 || up || known {
		t.Fatalf("got (%d, %v, %v, %v), want only the new balance", b, ok, up, known)
	}
}

func TestStatusCache_LatePollCannotOverwriteNewerResults(t *testing.T) {
	cache := NewStatusCache()
	// Both polls start at the same clock reading.
	cache.clock = &fakeClock{now: time.Now()}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	older := statusProbeWallet{
		fakeWallet: onlineWallet(1),
		onBalance: func(ctx context.Context) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		},
	}
	go func() {
		cache.poll(older)
		close(done)
	}()
	<-started
	cache.poll(onlineWallet(2))
	close(release)
	<-done
	if balance, ok, _, _ := cache.Get(); !ok || balance != 2 {
		t.Fatalf("late poll replaced newer reading: balance=%d, ok=%v", balance, ok)
	}
}

func TestStatusCache_StartPolling_StopsOnContextCancel(t *testing.T) {
	// Check both RPCs on the immediate poll and the next tick, then
	// cancel while both calls are still in progress.
	started := make(chan context.Context, 4)
	probe := func() func(context.Context) {
		first := true
		return func(ctx context.Context) {
			started <- ctx
			if !first {
				<-ctx.Done()
			}
			first = false
		}
	}
	wallet := statusProbeWallet{onlineWallet(1), probe(), probe()}
	cache := NewStatusCache()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	const interval = 50 * time.Millisecond
	go func() {
		cache.StartPolling(ctx, wallet, interval)
		close(done)
	}()
	for range 4 {
		select {
		case call := <-started:
			if deadline, ok := call.Deadline(); !ok || time.Until(deadline) > interval {
				t.Fatalf("expected a deadline within one interval, got %v", deadline)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for balance and connectivity polls")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poller did not return after cancellation")
	}
}

func TestStatusCache_StartPolling_RejectsInvalidInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Minute} {
		cache := NewStatusCache()
		cache.StartPolling(context.Background(), nil, interval)
	}
}

func TestStatusCache_HTTPExpiryAndRecovery(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	cache := NewStatusCache()
	cache.clock = clock
	wallet := onlineWallet(1234567)
	h := newTestHandlerWithCache(&fakeRepo{}, wallet, clock, cache)
	check := func(wantStatus int, wantBalance string) {
		t.Helper()
		health, index := httptest.NewRecorder(), httptest.NewRecorder()
		h.Healthz(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		h.Index(index, httptest.NewRequest(http.MethodGet, "/", nil))
		if health.Code != wantStatus || index.Code != http.StatusOK || !strings.Contains(index.Body.String(), wantBalance) {
			t.Fatalf("health=%d index=%d, want health=%d and balance text %q", health.Code, index.Code, wantStatus, wantBalance)
		}
	}

	const interval = 7 * time.Second
	cache.refresh(context.Background(), wallet, interval)
	clock.now = clock.now.Add(2*interval - time.Nanosecond)
	check(http.StatusOK, "1.234567")
	clock.now = clock.now.Add(time.Nanosecond)
	check(http.StatusServiceUnavailable, "balance unavailable")
	if b, ok, up, known := cache.Get(); b != 0 || ok || up || known {
		t.Fatalf("expired data still available: (%d, %v, %v, %v)", b, ok, up, known)
	}
	cache.refresh(context.Background(), onlineWallet(2345678), interval)
	check(http.StatusOK, "2.345678")
}

// TestStatusCache_ConcurrentReadsAndWrites exercises many concurrent Get
// calls against a single background poller, so `go test -race` can catch
// any unsynchronized access to the cached snapshot.
func TestStatusCache_ConcurrentReadsAndWrites(t *testing.T) {
	wallet := &fakeWallet{
		balanceResp: &tari_generated.GetBalanceResponse{AvailableBalance: 123},
		connectivity: &tari_generated.CheckConnectivityResponse{
			Status: tari_generated.CheckConnectivityResponse_Online,
		},
	}
	cache := NewStatusCache()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.StartPolling(ctx, wallet, time.Millisecond)
	}()
	defer func() {
		cancel()
		<-done
	}()

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				cache.Get()
			}
		}()
	}
	wg.Wait()
}
