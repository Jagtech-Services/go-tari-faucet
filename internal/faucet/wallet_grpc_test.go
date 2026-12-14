package faucet

import (
	"context"
	"math"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jagtech-Services/go-tari-grpc-lib/v3/tari_generated"
	"github.com/Jagtech-Services/go-tari-lib/v3/address"
	"github.com/Jagtech-Services/go-tari-lib/v3/walletGRPC"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Exercise the actual client and its error classification on the wire.
type transferServer struct {
	tari_generated.UnimplementedWalletServer
	calls atomic.Int32
	want  string
	reply *tari_generated.TransferResult
	err   error
}

const contractAmount = 1_500_001

func (s *transferServer) Transfer(ctx context.Context, req *tari_generated.TransferRequest) (*tari_generated.TransferResponse, error) {
	s.calls.Add(1)
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 31*time.Second {
		return nil, status.Error(codes.InvalidArgument, "expected a bounded transfer deadline")
	}
	if req.SingleTx || len(req.Recipients) != 1 {
		return nil, status.Error(codes.InvalidArgument, "expected one recipient with single_tx=false")
	}
	r := req.Recipients[0]
	addr, err := address.Parse(r.Address)
	if err != nil || addr.Network() != address.Esmeralda || !addr.Features().Contains(address.FeatureOneSided) ||
		r.Address != s.want || r.PaymentType != tari_generated.PaymentRecipient_ONE_SIDED ||
		r.Amount != contractAmount || r.FeePerGram != 5 {
		return nil, status.Errorf(codes.InvalidArgument, "unexpected payment recipient: %v", r)
	}
	if s.err != nil {
		// A lookup can fail after the wallet has accepted the transfer.
		return nil, s.err
	}
	return &tari_generated.TransferResponse{Results: []*tari_generated.TransferResult{s.reply}}, nil
}

func newInMemoryWallet(t *testing.T, wallet tari_generated.WalletServer) *walletGRPC.Client {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	tari_generated.RegisterWalletServer(server, wallet)
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Errorf("in-memory wallet: %v", err)
		}
	}()
	t.Cleanup(server.Stop)

	client, err := NewWalletClient("passthrough:///wallet",
		// Even if a resolver supplies a retry policy, a lost response must
		// leave us with one transfer attempt.
		grpc.WithDefaultServiceConfig(`{"methodConfig":[{"name":[{}],"retryPolicy":{
            "maxAttempts":3,"initialBackoff":"0.001s","maxBackoff":"0.01s","backoffMultiplier":2,
            "retryableStatusCodes":["UNAVAILABLE"]}}]}`),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestDispenseWalletGRPC(t *testing.T) {
	destination, err := address.Parse(validDualTestnetAddress(t, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		txID     uint64
		message  string
		rpcError error
	}{
		{name: "accepted", txID: 42},
		{name: "accepted zero ID", txID: 0},
		{name: "accepted awaiting broadcast", txID: math.MaxUint64, message: "Transaction saved for later broadcast"},
		{name: "lookup failed after acceptance", rpcError: status.Error(codes.NotFound, "transaction lookup timed out")},
		{name: "lost acknowledgement", rpcError: status.Error(codes.Unavailable, "reply lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &transferServer{want: destination.Base58(), err: tc.rpcError}
			server.reply = &tari_generated.TransferResult{
				Address: server.want, IsSuccess: true, TransactionId: tc.txID, FailureMessage: tc.message,
			}
			repo := &fakeRepo{}
			clock := &fakeClock{now: time.Now()}
			svc := Service{
				Repo: repo, Clock: clock, Wallet: newInMemoryWallet(t, server),
				Config: Config{DispenseAmount: contractAmount, RateLimitWindow: time.Hour},
			}
			got := svc.Dispense(context.Background(), destination.Hex(), "192.0.2.1")
			if len(repo.recorded) != 1 || repo.recorded[0].Address != server.want ||
				repo.recorded[0].Amount != contractAmount || got.Amount != contractAmount {
				t.Fatalf("unexpected audit rows %v for result %+v", repo.recorded, got)
			}
			row := repo.recorded[0]
			if tc.rpcError != nil {
				if got.Outcome != OutcomePending || !repo.pending[row.ID] || row.Success {
					t.Fatalf("ambiguous transfer lost its hold: result %+v, row %+v", got, row)
				}
				clock.now = clock.now.Add(2 * time.Hour)
			} else if got.Outcome != OutcomeSuccess || got.BroadcastPending != (tc.message != "") ||
				got.TxID != tc.txID || !row.Success || row.TxID != tc.txID || repo.pending[row.ID] {
				t.Fatalf("unexpected wallet acceptance: result %+v, row %+v", got, row)
			}

			// Even after an ambiguous call's normal window has passed, the
			// same address in another encoding must not trigger a second send.
			retry := svc.Dispense(context.Background(), destination.Base58(), "192.0.2.2")
			if retry.Outcome != OutcomeRateLimited || retry.RetryAfter.IsZero() != (tc.rpcError != nil) ||
				server.calls.Load() != 1 || len(repo.recorded) != 1 {
				t.Fatalf("retry %+v, transfer count %d, rows %v", retry, server.calls.Load(), repo.recorded)
			}
		})
	}
}
