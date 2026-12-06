package btcwallet

import (
	"fmt"
	"sync"
	"testing"

	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestCreateAccountSuccess verifies that CreateAccount derives a wallet-owned
// account under the requested key scope and exposes its metadata.
func TestCreateAccountSuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accountName string
		keyScope    waddrmgr.KeyScope
	}{
		{
			name:        "taproot account created",
			accountName: "custom-taproot",
			keyScope:    waddrmgr.KeyScopeBIP0086,
		},
		{
			name:        "witness pubkey account created",
			accountName: "custom-p2wkh",
			keyScope:    waddrmgr.KeyScopeBIP0084,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Create an unlocked SQLite wallet.
			w := newSQLiteUnitTestWallet(t)

			// Act: Create the requested custom account.
			props, err := w.CreateAccount(
				test.keyScope, test.accountName,
			)

			// Assert: Verify the account was created in the
			// requested key scope with account number 1.
			require.NoError(t, err)
			require.Equal(t, test.accountName, props.AccountName)
			require.Equal(t, test.keyScope, props.KeyScope)
			require.NotNil(t, props.AccountNumber)
			require.Equal(
				t, base.AccountNumber(1), *props.AccountNumber,
			)
		})
	}
}

// TestCreateAccountValidationError verifies that reserved, empty, and duplicate
// account names (both within the same scope and across different scopes) are
// rejected.
func TestCreateAccountValidationError(t *testing.T) {
	t.Parallel()

	const existingName = "existing-custom"

	tests := []struct {
		name        string
		accountName string
		keyScope    waddrmgr.KeyScope
		expectedErr string
	}{
		{
			name:        "empty name rejected",
			accountName: "",
			keyScope:    waddrmgr.KeyScopeBIP0086,
			expectedErr: "account name is required",
		},
		{
			name:        "default account name reserved",
			accountName: lnwallet.DefaultAccountName,
			keyScope:    waddrmgr.KeyScopeBIP0086,
			expectedErr: "reserved by the wallet",
		},
		{
			name:        "imported account name reserved",
			accountName: waddrmgr.ImportedAddrAccountName,
			keyScope:    waddrmgr.KeyScopeBIP0086,
			expectedErr: "reserved by the wallet",
		},
		{
			name:        "duplicate in requested scope rejected",
			accountName: existingName,
			keyScope:    waddrmgr.KeyScopeBIP0084,
			expectedErr: "already exists",
		},
		{
			name:        "duplicate in other scope rejected",
			accountName: existingName,
			keyScope:    waddrmgr.KeyScopeBIP0086,
			expectedErr: "already exists",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Create an unlocked SQLite wallet with one
			// pre-existing custom account under BIP-0084.
			w := newSQLiteUnitTestWallet(t)
			_, err := w.CreateAccount(
				waddrmgr.KeyScopeBIP0084, existingName,
			)
			require.NoError(t, err)

			// Act: Attempt to create the invalid or duplicate
			// account.
			props, err := w.CreateAccount(
				test.keyScope, test.accountName,
			)

			// Assert: Verify the expected validation error is
			// returned without creating an account.
			require.ErrorContains(t, err, test.expectedErr)
			require.Nil(t, props)
		})
	}
}

// TestCreateAccountLockedWalletError asserts that a failure from a locked
// underlying wallet is surfaced with the account name attached.
func TestCreateAccountLockedWalletError(t *testing.T) {
	t.Parallel()

	// Arrange: Create and lock a SQLite wallet.
	w := newSQLiteUnitTestWallet(t)
	require.NoError(t, w.InternalWallet().Lock(t.Context()))

	// Act: Attempt to derive a new custom account while locked.
	_, err := w.CreateAccount(waddrmgr.KeyScopeBIP0086, "custom")

	// Assert: Verify the locked state error wraps base.ErrStateForbidden
	// and names the requested account.
	require.ErrorIs(t, err, base.ErrStateForbidden)
	require.ErrorContains(t, err, "custom")
}

// TestCreateAccountSerialisesCallersSuccess asserts that concurrent
// CreateAccount calls for the same custom name across distinct key scopes
// serialize cleanly so exactly one succeeds and the rest are rejected.
func TestCreateAccountSerialisesCallersSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Create an unlocked SQLite wallet and prepare 8 concurrent
	// callers racing to create "shared-custom" across alternating scopes.
	const callers = 8
	w := newSQLiteUnitTestWallet(t)
	scopes := []waddrmgr.KeyScope{
		waddrmgr.KeyScopeBIP0084,
		waddrmgr.KeyScopeBIP0086,
		waddrmgr.KeyScopeBIP0049Plus,
	}

	var (
		wg        sync.WaitGroup
		mtx       sync.Mutex
		successes int
		errChan   = make(chan error, callers)
	)

	// Act: Launch concurrent CreateAccount requests for both distinct and
	// colliding names.
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			_, err := w.CreateAccount(
				scopes[idx%len(scopes)], "shared-custom",
			)
			if err == nil {
				mtx.Lock()
				successes++
				mtx.Unlock()
			}

			_, distinctErr := w.CreateAccount(
				waddrmgr.KeyScopeBIP0086,
				fmt.Sprintf("custom-%d", idx),
			)
			errChan <- distinctErr
		}(i)
	}
	wg.Wait()
	close(errChan)

	// Assert: Every distinct account succeeded, exactly one caller created
	// "shared-custom", and ListAccounts resolves it to a single scope.
	for distinctErr := range errChan {
		require.NoError(t, distinctErr)
	}
	require.Equal(t, 1, successes)
	matched, err := w.ListAccounts("shared-custom", nil)
	require.NoError(t, err)
	require.Len(t, matched, 1)
}
