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
	defaultDiscoveryLeasePath  = "/run/olg/wan_dhcp_lease.json"
	defaultDiscoveryBucket     = "discovery_state"
	defaultDiscoveryLeaseKey   = "wan_dhcp"
	defaultDiscoveryPollPeriod = 10 * time.Second
)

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

	var lastPublished []byte
	ticker := time.NewTicker(defaultDiscoveryPollPeriod)
	defer ticker.Stop()

	lastPublished = r.relayDiscoveryLeaseOnce(ctx, defaultDiscoveryLeasePath, lastPublished, nil)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lastPublished = r.relayDiscoveryLeaseOnce(ctx, defaultDiscoveryLeasePath, lastPublished, nil)
		}
	}
}

func (r *Runtime) relayDiscoveryLeaseOnce(
	ctx context.Context,
	leasePath string,
	lastPublished []byte,
	publishFn func(context.Context, []byte) error,
) []byte {
	raw, err := os.ReadFile(leasePath)
	if err != nil {
		return lastPublished
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, lastPublished) {
		return lastPublished
	}

	var lease WANDHCPLeasePayload
	if err := json.Unmarshal(trimmed, &lease); err != nil {
		r.logWarn("invalid wan_dhcp lease payload", "path", leasePath, "error", err)
		return lastPublished
	}
	if err := validateWANDHCPLeasePayload(lease); err != nil {
		r.logWarn("rejected invalid wan_dhcp lease payload", "path", leasePath, "event_type", lease.EventType, "error", err)
		return lastPublished
	}

	if publishFn == nil {
		publishFn = func(pCtx context.Context, data []byte) error {
			return publishDiscoveryKV(pCtx, r.coreConfig.NATS, data)
		}
	}
	if err := publishFn(ctx, trimmed); err != nil {
		r.logWarn("failed to publish wan_dhcp to discovery_state KV", "error", err)
		return lastPublished
	}
	r.logInfo("published wan_dhcp lease to discovery_state KV", "event_type", lease.EventType)
	return append([]byte(nil), trimmed...)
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
