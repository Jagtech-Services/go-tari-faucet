package faucet

import (
	"errors"
	"math"
)

// Validate checks payout settings before opening the database or wallet.
func (c Config) Validate() error {
	if c.RateLimitWindow <= 0 {
		return errors.New("-rate-limit-window must be positive")
	}
	_, _, err := c.amountBounds()
	return err
}

// amountBounds returns the effective inclusive limits in microMinotari.
// A disabled range keeps fractional fixed amounts exact. A random range
// must contain at least one whole token. The audit column is a bigint.
func (c Config) amountBounds() (uint64, uint64, error) {
	minimum, maximum := c.DispenseAmount, c.MaxDispenseAmount
	if minimum == 0 || minimum > math.MaxInt64 || maximum > math.MaxInt64 {
		return 0, 0, errors.New("dispense amounts must fit a positive PostgreSQL bigint")
	}
	if maximum <= minimum {
		return minimum, minimum, nil
	}
	minimum = ((minimum-1)/microMinotariPerXTM + 1) * microMinotariPerXTM
	maximum -= maximum % microMinotariPerXTM
	if minimum > maximum {
		return 0, 0, errors.New("dispense range contains no whole token")
	}
	return minimum, maximum, nil
}

func (s *Service) chooseDispenseAmount() (uint64, error) {
	lo, hi, err := s.Config.amountBounds()
	if err != nil || lo == hi {
		return lo, err
	}
	random := s.Rand
	if random == nil {
		random = cryptoRandAmountRandomizer{}
	}
	tokens := random.IntRange(int64(lo/microMinotariPerXTM), int64(hi/microMinotariPerXTM))
	return uint64(tokens) * microMinotariPerXTM, nil
}
