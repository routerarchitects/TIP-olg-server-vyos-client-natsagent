package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRelayDiscoveryLeaseOnceDeduplicatesAndRetries(t *testing.T) {
	tmp := t.TempDir()
	leasePath := filepath.Join(tmp, "wan_dhcp_lease.json")

	r := &Runtime{}
	var published [][]byte
	var failOnce bool

	pub := func(_ context.Context, data []byte) error {
		if failOnce {
			return errors.New("nats unavailable")
		}
		published = append(published, append([]byte(nil), data...))
		return nil
	}

	// Missing file -> no-op
	last := r.relayDiscoveryLeaseOnce(context.Background(), leasePath, nil, pub)
	if len(published) != 0 || last != nil {
		t.Fatalf("expected no publish on missing file")
	}

	// Valid lease + transient error -> does not advance lastPublished, retries on next tick
	payload1 := []byte(`{"event_type":"BOUND","lease_ip":"203.0.113.15","lease_expiry":1789134000,"option_138":"198.51.100.10:15002","timestamp":1789126800}`)
	if err := os.WriteFile(leasePath, payload1, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	failOnce = true
	last = r.relayDiscoveryLeaseOnce(context.Background(), leasePath, last, pub)
	if len(published) != 0 || last != nil {
		t.Fatalf("expected retryable failure to keep lastPublished nil")
	}

	failOnce = false
	last = r.relayDiscoveryLeaseOnce(context.Background(), leasePath, last, pub)
	if len(published) != 1 || string(last) != string(payload1) {
		t.Fatalf("expected 1 publish after recovery, got %d", len(published))
	}

	// Identical payload -> deduplicated (no duplicate Put)
	last = r.relayDiscoveryLeaseOnce(context.Background(), leasePath, last, pub)
	if len(published) != 1 {
		t.Fatalf("expected duplicate poll to be skipped, got %d publishes", len(published))
	}

	// Updated lease (RENEW) -> published
	payload2 := []byte(`{"event_type":"RENEW","lease_ip":"203.0.113.15","lease_expiry":1789137600,"option_224":"controller.corp.com:15002","timestamp":1789130400}`)
	if err := os.WriteFile(leasePath, payload2, 0o644); err != nil {
		t.Fatalf("WriteFile 2: %v", err)
	}
	last = r.relayDiscoveryLeaseOnce(context.Background(), leasePath, last, pub)
	if len(published) != 2 || string(last) != string(payload2) {
		t.Fatalf("expected 2nd publish on lease change, got %d", len(published))
	}
}
