package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Telecominfraproject/olg-nats-agent-core/agentcore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	defaultDiscoveryLeasePath       = "/run/olg/wan_dhcp_lease.json"
	defaultDiscoveryBucket          = "discovery_state"
	defaultDiscoveryLeaseKey        = "wan_dhcp"
	defaultDiscoveryPollPeriod      = 10 * time.Second
	defaultDiscoveryReconcilePeriod = 60 * time.Second
	maxDiscoveryReconcileBackoff    = 5 * time.Minute
)

type discoveryRelayState struct {
	lastPublished    []byte
	lastReconcile    time.Time
	reconcileBackoff time.Duration
}

// WANDHCPLeasePayload matches the Phase 5 REQ-OLG-DISC-05.1 NATS KV schema.
type WANDHCPLeasePayload struct {
	EventType   string `json:"event_type"`
	LeaseIP     string `json:"lease_ip"`
	LeaseExpiry int64  `json:"lease_expiry"`
	Option138   string `json:"option_138,omitempty"`
	Option224   string `json:"option_224,omitempty"`
	Timestamp   int64  `json:"timestamp"`
}

func (r *Runtime) runDiscoveryRelayLoop(ctx context.Context) {
	defer r.wg.Done()

	var state discoveryRelayState
	ticker := time.NewTicker(defaultDiscoveryPollPeriod)
	defer ticker.Stop()

	r.relayDiscoveryLeaseStep(ctx, defaultDiscoveryLeasePath, &state, time.Now().UTC(), nil, nil, nil)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.relayDiscoveryLeaseStep(ctx, defaultDiscoveryLeasePath, &state, time.Now().UTC(), nil, nil, nil)
		}
	}
}

func (r *Runtime) relayDiscoveryLeaseOnce(
	ctx context.Context,
	leasePath string,
	lastPublished []byte,
	publishFn func(context.Context, []byte) error,
) []byte {
	state := discoveryRelayState{lastPublished: lastPublished}
	r.relayDiscoveryLeaseStep(ctx, leasePath, &state, time.Now().UTC(), publishFn, nil, nil)
	return state.lastPublished
}

func (r *Runtime) relayDiscoveryLeaseStep(
	ctx context.Context,
	leasePath string,
	state *discoveryRelayState,
	now time.Time,
	publishFn func(context.Context, []byte) error,
	getFn func(context.Context) ([]byte, bool, error),
	createFn func(context.Context, []byte) error,
) {
	if state.reconcileBackoff <= 0 {
		state.reconcileBackoff = defaultDiscoveryReconcilePeriod
	}
	raw, err := os.ReadFile(leasePath)
	if err != nil {
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}

	var lease WANDHCPLeasePayload
	if err := json.Unmarshal(trimmed, &lease); err != nil {
		r.logWarn("invalid wan_dhcp lease payload", "path", leasePath, "error", err)
		return
	}
	if err := validateWANDHCPLeasePayload(lease); err != nil {
		r.logWarn("rejected invalid wan_dhcp lease payload", "path", leasePath, "event_type", lease.EventType, "error", err)
		return
	}

	if bytes.Equal(trimmed, state.lastPublished) {
		// Periodically verify the key still exists in KV (recovers deleted key or recreated bucket).
		if state.lastReconcile.IsZero() || now.Sub(state.lastReconcile) < state.reconcileBackoff {
			return
		}
		if getFn == nil {
			getFn = func(gCtx context.Context) ([]byte, bool, error) {
				return fetchDiscoveryKV(gCtx, r.coreConfig.NATS)
			}
		}
		_, found, gErr := getFn(ctx)
		if gErr != nil {
			r.logWarn("failed to reconcile wan_dhcp in discovery_state KV", "error", gErr, "backoff", state.reconcileBackoff)
			state.lastReconcile = now
			nextBackoff := state.reconcileBackoff * 2
			if nextBackoff > maxDiscoveryReconcileBackoff {
				nextBackoff = maxDiscoveryReconcileBackoff
			}
			state.reconcileBackoff = nextBackoff
			return
		}
		state.lastReconcile = now
		state.reconcileBackoff = defaultDiscoveryReconcilePeriod
		if found {
			// Key is already present in KV; do not overwrite existing or newer state.
			return
		}
		// Only restore a missing key if it is an active lease that has not yet expired.
		if !isActiveUnexpiredLease(lease, now) {
			return
		}
		if createFn == nil {
			createFn = func(cCtx context.Context, data []byte) error {
				return createDiscoveryKV(cCtx, r.coreConfig.NATS, data)
			}
		}
		if err := createFn(ctx, trimmed); err != nil {
			if errors.Is(err, jetstream.ErrKeyExists) {
				// Another publisher created the key concurrently; preserve the newer record.
				r.logInfo("wan_dhcp key created concurrently during recovery; preserving existing entry")
				return
			}
			r.logWarn("failed to restore missing wan_dhcp in discovery_state KV", "error", err)
			return
		}
		r.logInfo("restored missing wan_dhcp lease in discovery_state KV", "event_type", lease.EventType)
		return
	}

	// Do not publish an already-expired active lease on startup or changed payload paths.
	// Withdrawal events (EXPIRE/RELEASE) with zero expiry remain allowed.
	switch strings.TrimSpace(lease.EventType) {
	case "BOUND", "RENEW", "REBIND":
		if !isActiveUnexpiredLease(lease, now) {
			r.logWarn("skipping expired active wan_dhcp lease", "path", leasePath, "event_type", lease.EventType, "lease_expiry", lease.LeaseExpiry)
			return
		}
	}

	if publishFn == nil {
		publishFn = func(pCtx context.Context, data []byte) error {
			return publishDiscoveryKV(pCtx, r.coreConfig.NATS, data)
		}
	}
	if err := publishFn(ctx, trimmed); err != nil {
		r.logWarn("failed to publish wan_dhcp to discovery_state KV", "error", err)
		return
	}
	state.lastPublished = append([]byte(nil), trimmed...)
	state.lastReconcile = now
	state.reconcileBackoff = defaultDiscoveryReconcilePeriod
	r.logInfo("published wan_dhcp lease to discovery_state KV", "event_type", lease.EventType)
}

func isActiveUnexpiredLease(lease WANDHCPLeasePayload, now time.Time) bool {
	switch strings.TrimSpace(lease.EventType) {
	case "BOUND", "RENEW", "REBIND":
		return lease.LeaseExpiry > 0 && now.Unix() < lease.LeaseExpiry
	default:
		return false
	}
}

func validateWANDHCPLeasePayload(lease WANDHCPLeasePayload) error {
	event := strings.TrimSpace(lease.EventType)
	switch event {
	case "BOUND", "RENEW", "REBIND":
		ipStr := strings.TrimSpace(lease.LeaseIP)
		if ipStr == "" || net.ParseIP(ipStr) == nil {
			return fmt.Errorf("invalid or missing lease_ip %q for active event %s", lease.LeaseIP, event)
		}
		if lease.Timestamp <= 0 {
			return fmt.Errorf("invalid timestamp %d for active event %s (must be > 0)", lease.Timestamp, event)
		}
		if lease.LeaseExpiry <= lease.Timestamp {
			return fmt.Errorf("invalid lease_expiry %d for active event %s (must be > timestamp %d)", lease.LeaseExpiry, event, lease.Timestamp)
		}
		return nil
	case "EXPIRE", "RELEASE":
		if lease.Timestamp <= 0 {
			return fmt.Errorf("invalid timestamp %d for withdrawal event %s (must be > 0)", lease.Timestamp, event)
		}
		if lease.LeaseExpiry != 0 {
			return fmt.Errorf("invalid lease_expiry %d for withdrawal event %s (must be 0)", lease.LeaseExpiry, event)
		}
		if strings.TrimSpace(lease.Option138) != "" || strings.TrimSpace(lease.Option224) != "" {
			return fmt.Errorf("withdrawal event %s must not carry discovery options", event)
		}
		return nil
	default:
		return fmt.Errorf("unsupported event_type %q", lease.EventType)
	}
}

func publishDiscoveryKV(ctx context.Context, natsCfg agentcore.NATSConfig, payload []byte) error {
	if len(natsCfg.Servers) == 0 {
		return errors.New("no NATS servers configured")
	}
	opts := []nats.Option{
		nats.Timeout(5 * time.Second),
	}
	if strings.TrimSpace(natsCfg.CredentialsFile) != "" {
		opts = append(opts, nats.UserCredentials(natsCfg.CredentialsFile))
	}
	if natsCfg.TLS != nil && natsCfg.TLS.Enabled {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: natsCfg.TLS.InsecureSkipVerify,
			ServerName:         natsCfg.TLS.ServerName,
		}
		if strings.TrimSpace(natsCfg.TLS.CAFile) != "" {
			caPEM, err := os.ReadFile(natsCfg.TLS.CAFile)
			if err != nil {
				return fmt.Errorf("read NATS CA %q: %w", natsCfg.TLS.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return fmt.Errorf("parse NATS CA %q", natsCfg.TLS.CAFile)
			}
			tlsCfg.RootCAs = pool
		}
		opts = append(opts, nats.Secure(tlsCfg))
	}

	nc, err := nats.Connect(strings.Join(natsCfg.Servers, ","), opts...)
	if err != nil {
		return fmt.Errorf("connect NATS for discovery relay: %w", err)
	}
	defer nc.Close()

	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("init jetstream for discovery relay: %w", err)
	}
	kv, err := js.KeyValue(ctx, defaultDiscoveryBucket)
	if err != nil {
		return fmt.Errorf("open KV bucket %s: %w", defaultDiscoveryBucket, err)
	}
	if _, err := kv.Put(ctx, defaultDiscoveryLeaseKey, payload); err != nil {
		return fmt.Errorf("put %s.%s: %w", defaultDiscoveryBucket, defaultDiscoveryLeaseKey, err)
	}
	return nil
}

// createDiscoveryKV conditionally creates wan_dhcp during missing-key recovery so a concurrent
// publisher's newer record is never overwritten.
func createDiscoveryKV(ctx context.Context, natsCfg agentcore.NATSConfig, payload []byte) error {
	if len(natsCfg.Servers) == 0 {
		return errors.New("no NATS servers configured")
	}
	opts := []nats.Option{
		nats.Timeout(5 * time.Second),
	}
	if strings.TrimSpace(natsCfg.CredentialsFile) != "" {
		opts = append(opts, nats.UserCredentials(natsCfg.CredentialsFile))
	}
	if natsCfg.TLS != nil && natsCfg.TLS.Enabled {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: natsCfg.TLS.InsecureSkipVerify,
			ServerName:         natsCfg.TLS.ServerName,
		}
		if strings.TrimSpace(natsCfg.TLS.CAFile) != "" {
			caPEM, err := os.ReadFile(natsCfg.TLS.CAFile)
			if err != nil {
				return fmt.Errorf("read NATS CA %q: %w", natsCfg.TLS.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return fmt.Errorf("parse NATS CA %q", natsCfg.TLS.CAFile)
			}
			tlsCfg.RootCAs = pool
		}
		opts = append(opts, nats.Secure(tlsCfg))
	}

	nc, err := nats.Connect(strings.Join(natsCfg.Servers, ","), opts...)
	if err != nil {
		return fmt.Errorf("connect NATS for discovery recovery: %w", err)
	}
	defer nc.Close()

	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("init jetstream for discovery recovery: %w", err)
	}
	kv, err := js.KeyValue(ctx, defaultDiscoveryBucket)
	if err != nil {
		return fmt.Errorf("open KV bucket %s: %w", defaultDiscoveryBucket, err)
	}
	if _, err := kv.Create(ctx, defaultDiscoveryLeaseKey, payload); err != nil {
		return fmt.Errorf("create %s.%s: %w", defaultDiscoveryBucket, defaultDiscoveryLeaseKey, err)
	}
	return nil
}

func fetchDiscoveryKV(ctx context.Context, natsCfg agentcore.NATSConfig) ([]byte, bool, error) {
	if len(natsCfg.Servers) == 0 {
		return nil, false, errors.New("no NATS servers configured")
	}
	opts := []nats.Option{
		nats.Timeout(5 * time.Second),
	}
	if strings.TrimSpace(natsCfg.CredentialsFile) != "" {
		opts = append(opts, nats.UserCredentials(natsCfg.CredentialsFile))
	}
	if natsCfg.TLS != nil && natsCfg.TLS.Enabled {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: natsCfg.TLS.InsecureSkipVerify,
			ServerName:         natsCfg.TLS.ServerName,
		}
		if strings.TrimSpace(natsCfg.TLS.CAFile) != "" {
			caPEM, err := os.ReadFile(natsCfg.TLS.CAFile)
			if err != nil {
				return nil, false, fmt.Errorf("read NATS CA %q: %w", natsCfg.TLS.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, false, fmt.Errorf("parse NATS CA %q", natsCfg.TLS.CAFile)
			}
			tlsCfg.RootCAs = pool
		}
		opts = append(opts, nats.Secure(tlsCfg))
	}

	nc, err := nats.Connect(strings.Join(natsCfg.Servers, ","), opts...)
	if err != nil {
		return nil, false, fmt.Errorf("connect NATS for discovery reconcile: %w", err)
	}
	defer nc.Close()

	js, err := jetstream.New(nc)
	if err != nil {
		return nil, false, fmt.Errorf("init jetstream for discovery reconcile: %w", err)
	}
	kv, err := js.KeyValue(ctx, defaultDiscoveryBucket)
	if err != nil {
		return nil, false, fmt.Errorf("open KV bucket %s: %w", defaultDiscoveryBucket, err)
	}
	entry, err := kv.Get(ctx, defaultDiscoveryLeaseKey)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("get %s.%s: %w", defaultDiscoveryBucket, defaultDiscoveryLeaseKey, err)
	}
	return append([]byte(nil), entry.Value()...), true, nil
}
