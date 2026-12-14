package faucet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
	"github.com/Jagtech-Services/go-tari-lib/v3/walletGRPC"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// WalletClient is the subset of *walletGRPC.Client used by the faucet.
// Each call gets an explicit deadline from its caller.
type WalletClient interface {
	SendTransactions(ctx context.Context, transactions []*tari_generated.PaymentRecipient, singleTx bool) (*tari_generated.TransferResponse, error)
	GetWalletConnectivity(ctx context.Context) (*tari_generated.CheckConnectivityResponse, error)
	GetBalances(ctx context.Context) (*tari_generated.GetBalanceResponse, error)
}

// NewWalletClient keeps the library's default transport and disables
// configured gRPC retries. A resolver policy must not replay a transfer.
func NewWalletClient(target string, opts ...grpc.DialOption) (*walletGRPC.Client, error) {
	options := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDisableRetry()}
	return walletGRPC.New(target, append(options, opts...)...)
}

// transfer issues at most one request. Once sent, let the wallet answer
// even if the browser disconnects. No database lock is held during the RPC.
func (s *Service) transfer(ctx context.Context, address string, amount uint64) Result {
	if err := ctx.Err(); err != nil {
		// Cancellation before dispatch is a definite no-send.
		return Result{Outcome: OutcomeError, Err: err}
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	response, err := s.Wallet.SendTransactions(sendCtx, []*tari_generated.PaymentRecipient{{
		Address: address, Amount: amount, FeePerGram: 5,
		PaymentType: tari_generated.PaymentRecipient_ONE_SIDED,
	}}, false)
	if err != nil {
		// InvalidArgument is pre-transfer validation. Even Internal and
		// NotFound can follow a successful send during the wallet's lookup.
		if response == nil && !errors.Is(err, walletGRPC.ErrAmbiguousBroadcast) && status.Code(err) == codes.InvalidArgument {
			return Result{Outcome: OutcomeError, Err: err}
		}
		return Result{Outcome: OutcomePending, Err: err}
	}
	return transferResult(address, response)
}

func transferResult(address string, response *tari_generated.TransferResponse) Result {
	results := response.GetResults()
	if len(results) != 1 || results[0] == nil {
		return Result{Outcome: OutcomePending, Err: errors.New("expected one wallet transfer result")}
	}
	r := results[0]
	if r.Address != "" && r.Address != address {
		return Result{Outcome: OutcomePending, Err: fmt.Errorf("wallet returned a different recipient (unverified transaction ID %d)", r.TransactionId)}
	}
	info := r.GetTransactionInfo()
	if info != nil && info.TxId != r.TransactionId {
		return Result{Outcome: OutcomePending, Err: fmt.Errorf("wallet returned inconsistent transaction IDs %d and %d", r.TransactionId, info.TxId)}
	}
	// A saved transaction awaiting broadcast can have IsSuccess=true
	// together with a message. Zero is a valid uint64 wallet ID.
	rejected := info != nil && info.Status == tari_generated.TransactionStatus_TRANSACTION_STATUS_REJECTED
	if r.IsSuccess && !rejected && !info.GetIsCancelled() && info.GetRejectedReason() == "" &&
		info.GetStatus() != tari_generated.TransactionStatus_TRANSACTION_STATUS_NOT_FOUND {
		pending := r.FailureMessage != ""
		if info != nil {
			switch info.Status {
			case tari_generated.TransactionStatus_TRANSACTION_STATUS_COMPLETED,
				tari_generated.TransactionStatus_TRANSACTION_STATUS_QUEUED,
				tari_generated.TransactionStatus_TRANSACTION_STATUS_PENDING:
				pending = true
			}
		}
		return Result{Outcome: OutcomeSuccess, TxID: r.TransactionId, BroadcastPending: pending}
	}
	if !r.IsSuccess && (rejected || (info == nil && r.TransactionId == 0 && strings.TrimSpace(r.FailureMessage) != "")) {
		reason := r.FailureMessage
		if reason == "" {
			reason = "wallet rejected transfer"
		}
		return Result{Outcome: OutcomeError, TxID: r.TransactionId, Err: errors.New(reason)}
	}
	return Result{Outcome: OutcomePending, TxID: r.TransactionId,
		Err: fmt.Errorf("inconclusive wallet transfer result (reported ID %d)", r.TransactionId)}
}
