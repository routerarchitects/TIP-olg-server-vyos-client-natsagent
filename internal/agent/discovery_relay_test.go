package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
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
	now := time.Now().UTC().Unix()
	payload1 := []byte(fmt.Sprintf(`{"event_type":"BOUND","lease_ip":"203.0.113.15","lease_expiry":%d,"option_138":"198.51.100.10:15002","timestamp":%d}`, now+3600, now-60))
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
	payload2 := []byte(fmt.Sprintf(`{"event_type":"RENEW","lease_ip":"203.0.113.15","lease_expiry":%d,"option_224":"controller.corp.com:15002","timestamp":%d}`, now+7200, now))
	if err := os.WriteFile(leasePath, payload2, 0o644); err != nil {
		t.Fatalf("WriteFile 2: %v", err)
	}
	last = r.relayDiscoveryLeaseOnce(context.Background(), leasePath, last, pub)
	if len(published) != 2 || string(last) != string(payload2) {
		t.Fatalf("expected 2nd publish on lease change, got %d", len(published))
	}
}

func TestRelayDiscoveryLeaseValidationAndWithdrawalRetry(t *testing.T) {
	now := time.Now().UTC().Unix()
	ts := now - 60
	exp := now + 3600
	cases := []struct {
		name    string
		payload string
		wantPub bool
	}{
		{
			name:    "valid BOUND with options",
			payload: fmt.Sprintf(`{"event_type":"BOUND","lease_ip":"203.0.113.15","lease_expiry":%d,"option_138":"198.51.100.10:15002","timestamp":%d}`, exp, ts),
			wantPub: true,
		},
		{
			name:    "valid RENEW without options",
			payload: fmt.Sprintf(`{"event_type":"RENEW","lease_ip":"203.0.113.15","lease_expiry":%d,"timestamp":%d}`, exp, ts),
			wantPub: true,
		},
		{
			name:    "valid REBIND with IPv6",
			payload: fmt.Sprintf(`{"event_type":"REBIND","lease_ip":"2001:db8::1","lease_expiry":%d,"option_224":"ctrl.example.com:15002","timestamp":%d}`, exp, ts),
			wantPub: true,
		},
		{
			name:    "valid EXPIRE zero expiry cleared options",
			payload: `{"event_type":"EXPIRE","lease_ip":"203.0.113.15","lease_expiry":0,"option_138":"","option_224":"","timestamp":1789126800}`,
			wantPub: true,
		},
		{
			name:    "valid RELEASE zero expiry empty ip",
			payload: `{"event_type":"RELEASE","lease_ip":"","lease_expiry":0,"timestamp":1789126800}`,
			wantPub: true,
		},
		{
			name:    "reject empty event_type",
			payload: `{"event_type":"","lease_ip":"203.0.113.15","lease_expiry":1789134000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject unknown event_type",
			payload: `{"event_type":"PREINIT","lease_ip":"203.0.113.15","lease_expiry":1789134000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject lowercase event_type",
			payload: `{"event_type":"bound","lease_ip":"203.0.113.15","lease_expiry":1789134000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject missing lease_ip on active event",
			payload: `{"event_type":"BOUND","lease_expiry":1789134000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject invalid lease_ip on active event",
			payload: `{"event_type":"BOUND","lease_ip":"not-an-ip","lease_expiry":1789134000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject zero timestamp on active event",
			payload: `{"event_type":"BOUND","lease_ip":"203.0.113.15","lease_expiry":1789134000,"timestamp":0}`,
			wantPub: false,
		},
		{
			name:    "reject lease_expiry equal to timestamp",
			payload: `{"event_type":"BOUND","lease_ip":"203.0.113.15","lease_expiry":1789126800,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject lease_expiry before timestamp",
			payload: `{"event_type":"RENEW","lease_ip":"203.0.113.15","lease_expiry":1789120000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject EXPIRE with non-zero lease_expiry",
			payload: `{"event_type":"EXPIRE","lease_ip":"203.0.113.15","lease_expiry":1789134000,"timestamp":1789126800}`,
			wantPub: false,
		},
		{
			name:    "reject RELEASE carrying option_224",
			payload: `{"event_type":"RELEASE","lease_ip":"203.0.113.15","lease_expiry":0,"option_224":"ctrl.example.com:15002","timestamp":1789126800}`,
			wantPub: false,
		},
	}

	prev := []byte(`{"event_type":"BOUND","lease_ip":"198.51.100.5","lease_expiry":1789134000,"timestamp":1789126800}`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			leasePath := filepath.Join(t.TempDir(), "wan_dhcp_lease.json")
			if err := os.WriteFile(leasePath, []byte(tc.payload), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			r := &Runtime{}
			calls := 0
			last := r.relayDiscoveryLeaseOnce(context.Background(), leasePath, prev, func(_ context.Context, _ []byte) error {
				calls++
				return nil
			})
			if tc.wantPub {
				if calls != 1 || string(last) != tc.payload {
					t.Fatalf("expected publish and updated lastPublished; calls=%d last=%q", calls, string(last))
				}
			} else {
				if calls != 0 || string(last) != string(prev) {
					t.Fatalf("expected invalid payload rejected leaving lastPublished unchanged; calls=%d last=%q", calls, string(last))
				}
			}
		})
	}

	t.Run("failed withdrawal Put keeps lastPublished and retries", func(t *testing.T) {
		leasePath := filepath.Join(t.TempDir(), "wan_dhcp_lease.json")
		expire := []byte(`{"event_type":"EXPIRE","lease_ip":"198.51.100.5","lease_expiry":0,"option_138":"","option_224":"","timestamp":1789130000}`)
		if err := os.WriteFile(leasePath, expire, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		r := &Runtime{}
		calls := 0
		fail := true
		pub := func(_ context.Context, _ []byte) error {
			calls++
			if fail {
				return errors.New("kv put failed")
			}
			return nil
		}
		last := r.relayDiscoveryLeaseOnce(context.Background(), leasePath, prev, pub)
		if calls != 1 || string(last) != string(prev) {
			t.Fatalf("expected failed withdrawal Put to keep previous lastPublished; calls=%d last=%q", calls, string(last))
		}
		fail = false
		last = r.relayDiscoveryLeaseOnce(context.Background(), leasePath, last, pub)
		if calls != 2 || string(last) != string(expire) {
			t.Fatalf("expected retry of withdrawal Put to succeed; calls=%d last=%q", calls, string(last))
		}
	})
}

func TestRelayDiscoveryLeasePeriodicReconcileAndExpiry(t *testing.T) {
	leasePath := filepath.Join(t.TempDir(), "wan_dhcp_lease.json")
	payload := []byte(`{"event_type":"BOUND","lease_ip":"203.0.113.15","lease_expiry":1789134000,"option_224":"ctrl.example.com:15002","timestamp":1789126800}`)
	if err := os.WriteFile(leasePath, payload, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	r := &Runtime{}
	var state discoveryRelayState
	var puts [][]byte
	pub := func(_ context.Context, data []byte) error {
		puts = append(puts, append([]byte(nil), data...))
		return nil
	}

	t0 := time.Unix(1789127000, 0).UTC()
	var creates [][]byte
	createFn := func(_ context.Context, data []byte) error {
		creates = append(creates, append([]byte(nil), data...))
		return nil
	}

	// 1. Initial publish.
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &state, t0, pub, nil, createFn)
	if len(puts) != 1 || len(creates) != 0 {
		t.Fatalf("expected 1 initial put and 0 creates, got puts=%d creates=%d", len(puts), len(creates))
	}

	// 2. Healthy present key after reconcile period -> 0 extra writes.
	getCalls := 0
	presentGet := func(context.Context) ([]byte, bool, error) {
		getCalls++
		return []byte(`{"event_type":"RENEW","timestamp":1789128000}`), true, nil
	}
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &state, t0.Add(61*time.Second), pub, presentGet, createFn)
	if getCalls != 1 || len(puts) != 1 || len(creates) != 0 {
		t.Fatalf("expected 1 get and 0 extra writes when key present; getCalls=%d puts=%d creates=%d", getCalls, len(puts), len(creates))
	}

	// 3. Missing key (deleted or recreated bucket) while lease is still valid -> conditional kv.Create restores original snapshot.
	missingGet := func(context.Context) ([]byte, bool, error) {
		getCalls++
		return nil, false, nil
	}
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &state, t0.Add(122*time.Second), pub, missingGet, createFn)
	if len(puts) != 1 || len(creates) != 1 || string(creates[0]) != string(payload) {
		t.Fatalf("expected missing valid lease restored via create verbatim; puts=%d creates=%d", len(puts), len(creates))
	}

	// 3b. Concurrent key creation (ErrKeyExists) during recovery -> treated as success, no Put overwrite.
	existsCalls := 0
	existsCreate := func(context.Context, []byte) error {
		existsCalls++
		return jetstream.ErrKeyExists
	}
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &state, t0.Add(183*time.Second), pub, missingGet, existsCreate)
	if existsCalls != 1 || len(puts) != 1 {
		t.Fatalf("expected concurrent ErrKeyExists handled without Put overwrite; existsCalls=%d puts=%d", existsCalls, len(puts))
	}

	// 4. Missing key AFTER lease expiry -> must NOT revive expired lease.
	expiredTime := time.Unix(1789134001, 0).UTC()
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &state, expiredTime, pub, missingGet, createFn)
	if len(puts) != 1 || len(creates) != 1 {
		t.Fatalf("expected expired lease NOT revived, got puts=%d creates=%d", len(puts), len(creates))
	}

	// 5. Reconcile read error applies bounded backoff.
	errGet := func(context.Context) ([]byte, bool, error) {
		getCalls++
		return nil, false, errors.New("nats timeout")
	}
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &state, expiredTime.Add(61*time.Second), pub, errGet, createFn)
	if state.reconcileBackoff != 2*defaultDiscoveryReconcilePeriod {
		t.Fatalf("expected backoff doubled to %v, got %v", 2*defaultDiscoveryReconcilePeriod, state.reconcileBackoff)
	}

	// 6. Fresh agent restart (empty lastPublished) with expired active lease MUST NOT publish.
	var restartState discoveryRelayState
	r.relayDiscoveryLeaseStep(context.Background(), leasePath, &restartState, expiredTime, pub, nil, createFn)
	if len(puts) != 1 || len(creates) != 1 || restartState.lastPublished != nil {
		t.Fatalf("expected expired active lease skipped on startup, got puts=%d creates=%d lastPublished=%q", len(puts), len(creates), string(restartState.lastPublished))
	}
}
