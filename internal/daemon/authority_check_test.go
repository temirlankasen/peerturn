package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/temirlankasen/peerturn/internal/keystore"
)

// The responder reports a timeout only when the key read itself was stopped, so
// the check must keep that cause there and add it to no other refusal.
func TestAuthorityCheckKeepsTheCauseOfAnInterruptedKeyRead(t *testing.T) {
	parallelDaemonTest(t)
	dir := fileAuthorityFixture(t)
	backend := &memoryKeyStore{}
	if err := MigrateAuthoritySecrets(t.Context(), dir, backend); err != nil {
		t.Fatal(err)
	}
	d, err := Open(t.Context(), Options{StateDir: dir, KeyStore: backend})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := d.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	backend.unavailable = true
	err = d.checkAuthorityKey(ended)
	if !errors.Is(err, keystore.ErrUnavailable) || !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted key read = %v", err)
	}
	err = d.checkAuthorityKey(t.Context())
	if !errors.Is(err, keystore.ErrUnavailable) || errors.Is(err, context.Canceled) {
		t.Fatalf("failed key read = %v", err)
	}
	// This refusal is found without reading the key, so the ended run is not its cause.
	d.authorityKeyID = strings.Repeat("0", 32)
	err = d.checkAuthorityKey(ended)
	if !errors.Is(err, keystore.ErrUnavailable) || errors.Is(err, context.Canceled) {
		t.Fatalf("metadata refusal = %v", err)
	}
}
