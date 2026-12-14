package faucet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWalletTransferEvidence(t *testing.T) {
	const addr = "recipient"
	type tx = tari_generated.TransactionInfo
	type reply = tari_generated.TransferResult
	rejected := &tx{TxId: 43, Status: tari_generated.TransactionStatus_TRANSACTION_STATUS_REJECTED, RejectedReason: "rejected"}
	for _, tc := range []struct {
		name             string
		reply            *reply
		outcome          Outcome
		broadcastPending bool
	}{
		{"nil entry", nil, OutcomePending, false},
		{"empty entry", &reply{}, OutcomePending, false},
		{"other address", &reply{Address: "another", IsSuccess: true}, OutcomePending, false},
		{"mismatched IDs", &reply{TransactionId: 43, IsSuccess: true, TransactionInfo: &tx{TxId: 44}}, OutcomePending, false},
		{"failure with unexplained ID", &reply{TransactionId: 43, FailureMessage: "uncertain"}, OutcomePending, false},
		{"contradictory success", &reply{IsSuccess: true, TransactionId: 43, TransactionInfo: rejected}, OutcomePending, false},
		{"cancelled", &reply{IsSuccess: true, TransactionInfo: &tx{IsCancelled: true}}, OutcomePending, false},
		{"rejection reason", &reply{IsSuccess: true, TransactionInfo: &tx{RejectedReason: "cancelled"}}, OutcomePending, false},
		{"not found", &reply{IsSuccess: true, TransactionInfo: &tx{Status: tari_generated.TransactionStatus_TRANSACTION_STATUS_NOT_FOUND}}, OutcomePending, false},
		{"declined before send", &reply{FailureMessage: "insufficient funds"}, OutcomeError, false},
		{"rejected after submission", &reply{TransactionId: 43, TransactionInfo: rejected}, OutcomeError, false},
		{"accepted and queued", &reply{IsSuccess: true, TransactionInfo: &tx{Status: tari_generated.TransactionStatus_TRANSACTION_STATUS_QUEUED}}, OutcomeSuccess, true},
		{"accepted awaiting broadcast", &reply{IsSuccess: true, TransactionInfo: &tx{Status: tari_generated.TransactionStatus_TRANSACTION_STATUS_COMPLETED}}, OutcomeSuccess, true},
		{"broadcast", &reply{Address: addr, IsSuccess: true, TransactionInfo: &tx{Status: tari_generated.TransactionStatus_TRANSACTION_STATUS_BROADCAST}}, OutcomeSuccess, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := transferResult(addr, &tari_generated.TransferResponse{Results: []*reply{tc.reply}})
			if got.Outcome != tc.outcome || got.BroadcastPending != tc.broadcastPending || (got.Err == nil) != (tc.outcome == OutcomeSuccess) {
				t.Fatalf("unexpected wallet decision: %+v", got)
			}
			if tc.outcome != OutcomePending && got.TxID != tc.reply.TransactionId {
				t.Fatalf("got transaction ID %d, want %d", got.TxID, tc.reply.TransactionId)
			}
		})
	}
	for _, resp := range []*tari_generated.TransferResponse{nil, {}, {Results: []*reply{{IsSuccess: true}, {IsSuccess: true}}}} {
		if got := transferResult(addr, resp); got.Outcome != OutcomePending || got.Err == nil {
			t.Fatalf("expected one unambiguous recipient result, got %+v", got)
		}
	}
}

func TestTransferRPCError(t *testing.T) {
	for _, code := range []codes.Code{codes.InvalidArgument, codes.Internal, codes.NotFound, codes.DeadlineExceeded, codes.Canceled, codes.Unavailable} {
		t.Run(code.String(), func(t *testing.T) {
			wallet := &fakeWallet{sendErr: status.Error(code, "wallet error")}
			svc := Service{Wallet: wallet}
			want := OutcomePending
			if code == codes.InvalidArgument {
				want = OutcomeError
			}
			got := svc.transfer(t.Context(), "destination", 1)
			if got.Outcome != want || !errors.Is(got.Err, wallet.sendErr) || len(wallet.sentRecipients) != 1 {
				t.Fatalf("wrong classification for %v: %+v", code, got)
			}
		})
	}
}

type cancelAfterReserve struct {
	*fakeRepo
	cancel context.CancelFunc
}

func (r cancelAfterReserve) ReserveDispense(ctx context.Context, address, ip string, amount uint64, window time.Duration, currentTime func() time.Time) (Reservation, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
		return Reservation{}, errors.New("reservation requires a deadline")
	}
	res, err := r.fakeRepo.ReserveDispense(ctx, address, ip, amount, window, currentTime)
	r.cancel()
	return res, err
}

func (r cancelAfterReserve) FinalizeDispense(ctx context.Context, id int64, success bool, reason string, txID uint64) error {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 5*time.Second || ctx.Err() != nil {
		return errors.New("finalization needs an independent deadline")
	}
	return r.fakeRepo.FinalizeDispense(ctx, id, success, reason, txID)
}

func TestCancellationBeforeDispatchReleasesReservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	addr := validTestnetAddress(t)
	repo := &fakeRepo{}
	wallet := &fakeWallet{sendResp: successResponse(5)}
	svc := Service{Repo: cancelAfterReserve{repo, cancel}, Wallet: wallet, Config: Config{DispenseAmount: 1_000_000, RateLimitWindow: time.Hour}}
	res := svc.Dispense(ctx, addr, "192.0.2.12")
	if res.Outcome != OutcomeError || !errors.Is(res.Err, context.Canceled) || len(wallet.sentRecipients) != 0 || len(repo.pending) != 0 || len(repo.recorded) != 1 {
		t.Fatalf("pre-dispatch cancellation left a hold or sent a payment: %+v", res)
	}
	svc.Repo = repo
	if got := svc.Dispense(t.Context(), addr, "192.0.2.12"); got.Outcome != OutcomeSuccess || len(wallet.sentRecipients) != 1 {
		t.Fatalf("definite no-send prevented retry: %+v", got)
	}
}

func TestInteractiveOnlyAddressStopsBeforeReservation(t *testing.T) {
	repo := &fakeRepo{}
	wallet := &fakeWallet{sendResp: successResponse(22)}
	svc := Service{Repo: repo, Wallet: wallet, Config: Config{DispenseAmount: 1_000_000, RateLimitWindow: time.Hour}}
	res := svc.Dispense(t.Context(), interactiveTestnetAddress(t), "192.0.2.12")
	if res.Outcome != OutcomeInvalidAddress || repo.lookupCalls != 0 || len(wallet.sentRecipients) != 0 {
		t.Fatalf("expected one-sided address validation before reservation: %+v", res)
	}
}
