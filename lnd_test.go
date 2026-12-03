package lnd

import (
	"context"
	"testing"

	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// startupSyncMock supplies the wallet operations used at the startup boundary.
type startupSyncMock struct {
	wallet.Controller
	mock.Mock
}

// WaitForSync returns the readiness result arranged by the test.
func (m *startupSyncMock) WaitForSync(ctx context.Context) error {
	args := m.Called(ctx)

	return args.Error(0)
}

// Resync lets the test report a busy wallet before the retry can commit.
func (m *startupSyncMock) Resync(ctx context.Context, height uint32) error {
	args := m.Called(ctx, height)

	return args.Error(0)
}

// TestWaitForWalletSynced checks the daemon's shutdown and wallet error
// mapping after the wallet's own cancellable wait returns.
func TestWaitForWalletSynced(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		shutdown bool
		waitErr  error
		wantErr  error
	}{
		{
			name:     "shutdown cancels wait",
			shutdown: true,
			waitErr:  context.Canceled,
		},
		{
			name:     "shutdown races readiness",
			shutdown: true,
		},
		{
			name:    "wallet stopped",
			waitErr: wallet.ErrWalletStopped,
			wantErr: wallet.ErrWalletStopped,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange the same shutdown-bound context as startup.
			// For shutdown cases, cancel it during the wait and
			// deliver the wallet result after cancellation.
			shutdown := make(chan struct{})
			ctx, cancel := lnutils.ContextFromQuit(shutdown)
			defer cancel()

			w := &startupSyncMock{}
			w.On("WaitForSync", ctx).Run(func(mock.Arguments) {
				if tc.shutdown {
					close(shutdown)
					<-ctx.Done()
				}
			}).Return(tc.waitErr).Once()
			t.Cleanup(func() { w.AssertExpectations(t) })

			// Act through the startup wait's error mapping.
			interrupted, err := waitForWalletSynced(
				ctx, w, shutdown,
			)

			// Assert shutdown is a clean interruption while an
			// independent wallet failure remains visible.
			require.Equal(t, tc.shutdown, interrupted)
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// TestRunStartupResyncWaitsBeforeRetry verifies that a transient busy state
// delays the next rewind attempt until wallet readiness.
func TestRunStartupResyncWaitsBeforeRetry(t *testing.T) {
	t.Parallel()

	// Arrange a rewind rejected during sync and a successful retry that
	// can only run after the wallet's readiness wait.
	ctx := t.Context()
	const height uint32 = 42
	w := &startupSyncMock{}
	busy := w.On("Resync", ctx, height).
		Return(wallet.ErrStateForbidden).Once()
	ready := w.On("WaitForSync", ctx).Return(nil).Once().NotBefore(busy)
	w.On("Resync", ctx, height).Return(nil).Once().NotBefore(ready)
	t.Cleanup(func() { w.AssertExpectations(t) })

	// Act while the daemon shutdown signal remains open.
	shutdown := make(chan struct{})
	interrupted, err := runStartupResync(ctx, w, w, height, shutdown)

	// Assert the retry lets startup proceed with the committed rewind.
	require.NoError(t, err)
	require.False(t, interrupted)
}
