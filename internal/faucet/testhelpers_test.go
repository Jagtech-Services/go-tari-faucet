package faucet

import (
	"crypto/rand"
	"testing"

	"github.com/Jagtech-Services/go-tari-lib/v3/address"
	"github.com/gtank/ristretto255"
)

// Successful sends exercise the same one-sided feature required by the wallet.
func validTestnetAddress(t *testing.T) string {
	t.Helper()
	return validDualTestnetAddress(t, false)
}

func interactiveTestnetAddress(t *testing.T) string {
	t.Helper()
	addr := address.NewSingleInteractiveOnly(randomTestnetPublicKey(t), address.Esmeralda)
	return addr.Base58()
}

func randomTestnetPublicKey(t *testing.T) address.CompressedPublicKey {
	t.Helper()
	var seed [64]byte
	if _, err := rand.Read(seed[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	scalar, err := new(ristretto255.Scalar).SetUniformBytes(seed[:])
	if err != nil {
		t.Fatalf("SetUniformBytes: %v", err)
	}
	elem := new(ristretto255.Element).ScalarBaseMult(scalar)
	key, err := address.PublicKeyFromCanonicalBytes(elem.Bytes())
	if err != nil {
		t.Fatalf("PublicKeyFromCanonicalBytes: %v", err)
	}
	return key
}

// validDualTestnetAddress generates a real, valid Esmeralda dual
// address (a genuine view key + spend key pair) and returns its base58
// encoding. When withPaymentID is true, a non-empty memo-field payment
// id is attached via address.NewDual, which automatically OR's
// address.FeaturePaymentID into the address's features whenever the
// memoFieldPaymentID argument is non-nil -- so this exercises the
// exact same feature-bit-setting path a real client would.
func validDualTestnetAddress(t *testing.T, withPaymentID bool) string {
	t.Helper()
	viewKey := randomTestnetPublicKey(t)
	spendKey := randomTestnetPublicKey(t)
	var memo []byte
	if withPaymentID {
		memo = []byte("test-payment-id")
	}
	addr, err := address.NewDual(viewKey, spendKey, address.Esmeralda, address.DefaultFeatures(), memo)
	if err != nil {
		t.Fatalf("address.NewDual: %v", err)
	}
	return addr.Base58()
}
