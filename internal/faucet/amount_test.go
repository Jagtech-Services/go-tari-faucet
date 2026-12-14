package faucet

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAmountBounds(t *testing.T) {
	for _, tc := range []struct {
		name             string
		min, max, lo, hi uint64
	}{
		{"fractional fixed", 1_500_001, 0, 1_500_001, 1_500_001},
		{"disabled range", 1_500_001, 1_500_000, 1_500_001, 1_500_001},
		{"minimum positive fixed", 1, 0, 1, 1},
		{"largest fixed", math.MaxInt64, 0, math.MaxInt64, math.MaxInt64},
		{"one eligible value", 1_500_000, 2_500_000, 2_000_000, 2_000_000},
		{"inclusive aligned", 1_000_000, 3_000_000, 1_000_000, 3_000_000},
		{"fractional limits", 1_500_000, 3_999_999, 2_000_000, 3_000_000},
		{"last whole token", math.MaxInt64 - 1_000_000, math.MaxInt64, 9_223_372_036_854_000_000, 9_223_372_036_854_000_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{DispenseAmount: tc.min, MaxDispenseAmount: tc.max, RateLimitWindow: time.Hour}
			if err := c.Validate(); err != nil {
				t.Fatal(err)
			}
			lo, hi, err := c.amountBounds()
			if err != nil || lo != tc.lo || hi != tc.hi {
				t.Fatalf("got %d..%d, want %d..%d, err=%v", lo, hi, tc.lo, tc.hi, err)
			}
		})
	}
}

func TestInvalidSettings(t *testing.T) {
	for _, cfg := range []Config{
		{DispenseAmount: 1, RateLimitWindow: 0},
		{DispenseAmount: 1, RateLimitWindow: -time.Second},
		{DispenseAmount: 0, RateLimitWindow: time.Hour},
		{DispenseAmount: 0, MaxDispenseAmount: 2_000_000, RateLimitWindow: time.Hour},
		{DispenseAmount: 100_000, MaxDispenseAmount: 900_000, RateLimitWindow: time.Hour},
		{DispenseAmount: 2_000_001, MaxDispenseAmount: 2_999_999, RateLimitWindow: time.Hour},
		{DispenseAmount: math.MaxInt64 - 1, MaxDispenseAmount: math.MaxInt64, RateLimitWindow: time.Hour},
		{DispenseAmount: math.MaxInt64 + 1, RateLimitWindow: time.Hour},
		{DispenseAmount: 1, MaxDispenseAmount: math.MaxUint64, RateLimitWindow: time.Hour},
	} {
		if err := cfg.Validate(); err == nil {
			t.Errorf("accepted invalid payout settings (%d..%d, window %s)", cfg.DispenseAmount, cfg.MaxDispenseAmount, cfg.RateLimitWindow)
		}
	}
}

func TestPayoutAmountsMatchFormReceiptAndAudit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		max           uint64
		choice        int64
		want          uint64
		form, receipt string
	}{
		{"fractional fixed", 0, 0, 1_500_001, "", "1.500001 tXTM"},
		{"one possible amount", 2_500_000, 0, 2_000_000, "receive 2 tXTM.", "2 tXTM"},
		{"random minimum", 3_999_999, 2, 2_000_000, "between 2 tXTM and 3 tXTM", "2 tXTM"},
		{"random maximum", 3_999_999, 3, 3_000_000, "between 2 tXTM and 3 tXTM", "3 tXTM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, wallet := &fakeRepo{}, &fakeWallet{sendResp: successResponse(100)}
			h := newTestHandler(repo, wallet, &fakeClock{now: time.Now()})
			h.Service.Config.DispenseAmount = 1_500_001
			h.Service.Config.MaxDispenseAmount = tc.max
			random := &fakeRandomizer{values: []int64{tc.choice}, panicOnCall: tc.choice == 0}
			h.Service.Rand = random
			rec := postDispense(h, validTestnetAddress(t))
			body := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(body, "Sent "+tc.receipt+" (tx id 100)") || !strings.Contains(body, tc.form) {
				t.Fatalf("status %d, expected effective range %q and receipt %q", rec.Code, tc.form, tc.receipt)
			}
			if len(repo.recorded) != 1 || repo.recorded[0].Amount != tc.want || !repo.recorded[0].Success ||
				len(wallet.sentRecipients) != 1 || len(wallet.sentRecipients[0]) != 1 || wallet.sentRecipients[0][0].Amount != tc.want || random.calls > 1 {
				t.Fatalf("want one payment of %d, got %+v, %+v, random calls %d", tc.want, repo.recorded, wallet.sentRecipients, random.calls)
			}
		})
	}
}
