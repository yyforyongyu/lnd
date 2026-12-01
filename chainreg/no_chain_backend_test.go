package chainreg

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestNoChainSourceEventSubscription checks that each termination path
// releases a reader waiting on the idle source.
func TestNoChainSourceEventSubscription(t *testing.T) {
	const (
		cancelParent = iota
		cancelSubscription
		stopSource
	)

	cases := []struct {
		name        string
		termination int
		wantErr     error
	}{
		{
			name:        "parent cancellation",
			termination: cancelParent,
			wantErr:     context.Canceled,
		},
		{
			name:        "subscription cancellation",
			termination: cancelSubscription,
			wantErr:     context.Canceled,
		},
		{
			name:        "source shutdown",
			termination: stopSource,
			wantErr:     nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange an active source and enroll an idle reader
			// under a parent context that the test can cancel.
			source := &NoChainSource{}
			require.NoError(t, source.Start(t.Context()))
			t.Cleanup(source.Stop)

			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			sub := source.SubscribeChainEvents(ctx)
			t.Cleanup(sub.Cancel)

			// Act at the selected lifetime boundary while there
			// are no chain events to wake the reader.
			switch tc.termination {
			case cancelParent:
				cancel()

			case cancelSubscription:
				sub.Cancel()

			case stopSource:
				source.Stop()
			}

			// Assert that Done announces retirement only after both
			// delivery channels are closed. Check without waiting
			// on them so an ordering failure cannot hang the test.
			select {
			case <-sub.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("subscription did not retire")
			}

			select {
			case _, open := <-sub.BlockEvents():
				require.False(t, open)
			default:
				t.Fatal("block event channel is still open")
			}

			select {
			case _, open := <-sub.MempoolTxns():
				require.False(t, open)
			default:
				t.Fatal("mempool channel is still open")
			}

			// Repeating termination through the other entry points
			// must leave the first reported cause available.
			cancel()
			sub.Cancel()
			source.Stop()
			require.ErrorIs(t, sub.Err(), tc.wantErr)
		})
	}
}

// TestNoChainSourceWatchRegistration checks admission even when a watch
// has no work to do on the static chain.
func TestNoChainSourceWatchRegistration(t *testing.T) {
	// Arrange two idle subscriptions so explicit cancellation and source
	// shutdown can retire different readers. Use an empty watch set just
	// as the wallet can during refresh.
	ctx := t.Context()
	source := &NoChainSource{}
	require.NoError(t, source.Start(ctx))
	t.Cleanup(source.Stop)
	sub := source.SubscribeChainEvents(ctx)
	retired := source.SubscribeChainEvents(ctx)
	request, cancel := context.WithCancel(ctx)
	cancel()

	// Act by registering both watches while the subscription is live,
	// first with a live request and then with a canceled one.
	t.Run("live request", func(t *testing.T) {
		// Assert that the static source admits both no-op watches.
		require.NoError(t, sub.WatchAddrs(ctx, nil))
		require.NoError(t, sub.WatchOutputs(ctx, nil))
	})
	t.Run("canceled request", func(t *testing.T) {
		// Assert that a live handle can't admit a canceled request.
		require.ErrorIs(
			t, sub.WatchAddrs(request, nil), context.Canceled,
		)
		require.ErrorIs(
			t, sub.WatchOutputs(request, nil), context.Canceled,
		)
	})

	// Act by canceling one handle and stopping the source. Try a live
	// request on each so only the subscription's state can reject it.
	retired.Cancel()
	source.Stop()
	t.Run("canceled subscription", func(t *testing.T) {
		// Assert that both methods propagate the terminal error.
		require.ErrorIs(
			t, retired.WatchAddrs(ctx, nil), context.Canceled,
		)
		require.ErrorIs(
			t, retired.WatchOutputs(ctx, nil), context.Canceled,
		)
	})
	t.Run("stopped source", func(t *testing.T) {
		// Assert that even a clean Stop prevents later registrations.
		require.ErrorIs(t, sub.WatchAddrs(ctx, nil), context.Canceled)
		require.ErrorIs(t, sub.WatchOutputs(ctx, nil), context.Canceled)
	})
}
