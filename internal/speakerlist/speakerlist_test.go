// SPDX-License-Identifier:Apache-2.0

package speakerlist

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
)

func TestSecretKeyFor(t *testing.T) {
	// The digest of the empty input is a public constant, so no part of it
	// may show up in a derived key.
	emptyDigest := sha256.Sum256(nil)

	secrets := []string{
		"s",
		"metallb",
		// 22 characters, the shape of the key CreateMlSecret generates.
		"TB6Su+iJ8AObGAX7x9NEnw",
		// Longer than the key, and sharing the first 32 bytes.
		"0123456789abcdef0123456789abcdefone",
		"0123456789abcdef0123456789abcdeftwo",
	}

	seen := map[string]string{}
	for _, secret := range secrets {
		key := secretKeyFor(secret)
		if len(key) != 32 {
			t.Fatalf("secret %q: got a %d byte key, want 32", secret, len(key))
		}

		inClear := secret
		if len(inClear) > len(key) {
			inClear = inClear[:len(key)]
		}
		if bytes.HasPrefix(key, []byte(inClear)) {
			t.Errorf("secret %q: key %x starts with the secret in the clear", secret, key)
		}
		if bytes.Contains(key, emptyDigest[:8]) {
			t.Errorf("secret %q: key %x is padded with the digest of the empty input", secret, key)
		}
		if other, ok := seen[string(key)]; ok {
			t.Errorf("secrets %q and %q both derive key %x", other, secret, key)
		}
		seen[string(key)] = secret
	}
}

func fullMemberlistFileConfig() map[string]any {
	return map[string]any{
		"TCPTimeout":              "10s",
		"IndirectChecks":          3,
		"RetransmitMult":          6000,
		"SuspicionMult":           4,
		"SuspicionMaxTimeoutMult": 6,
		"PushPullInterval":        "30s",
		"ProbeTimeout":            "500ms",
		"ProbeInterval":           "1s",
		"DisableTcpPings":         true,
		"AwarenessMaxMultiplier":  8,
		"GossipNodes":             3,
		"GossipInterval":          "200ms",
		"GossipToTheDeadTime":     "10m",
		"GossipVerifyIncoming":    false,
		"GossipVerifyOutgoing":    false,
		"EnableCompression":       false,
		"HandoffQueueDepth":       1024,
		"UDPBufferSize":           1400,
		"QueueCheckInterval":      "30s",
	}
}

func writeMemberlistFileConfig(t *testing.T, fc map[string]any) string {
	t.Helper()
	data, err := json.Marshal(fc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTryToLoadMemberListConfig(t *testing.T) {
	cfg, err := tryToLoadMemberListConfig(writeMemberlistFileConfig(t, fullMemberlistFileConfig()), log.NewNopLogger())
	if err != nil {
		t.Fatalf("full config: %v", err)
	}
	if cfg.RetransmitMult != 6000 || cfg.GossipNodes != 3 || !cfg.DisableTcpPings ||
		cfg.GossipToTheDeadTime != 10*time.Minute || cfg.ProbeTimeout != 500*time.Millisecond {
		t.Errorf("full config not applied: %+v", cfg)
	}

	tests := []struct {
		name    string
		edit    func(map[string]any)
		wantErr string
	}{
		{"missing int", func(fc map[string]any) { delete(fc, "RetransmitMult") }, "RetransmitMult"},
		{"missing bool", func(fc map[string]any) { delete(fc, "GossipVerifyIncoming") }, "GossipVerifyIncoming"},
		{"missing duration", func(fc map[string]any) { delete(fc, "GossipToTheDeadTime") }, "GossipToTheDeadTime"},
		{"null int", func(fc map[string]any) { fc["GossipNodes"] = nil }, "GossipNodes"},
		{"misspelled key", func(fc map[string]any) {
			delete(fc, "UDPBufferSize")
			fc["UDPBufSize"] = 1400
		}, "UDPBufferSize"},
		{"several missing", func(fc map[string]any) {
			delete(fc, "IndirectChecks")
			delete(fc, "EnableCompression")
		}, "IndirectChecks, EnableCompression"},
		{"bad duration", func(fc map[string]any) { fc["ProbeInterval"] = "1" }, "ProbeInterval"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc := fullMemberlistFileConfig()
			tc.edit(fc)
			_, err := tryToLoadMemberListConfig(writeMemberlistFileConfig(t, fc), log.NewNopLogger())
			if err == nil {
				t.Fatalf("expected an error mentioning %s", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not mention %s", err, tc.wantErr)
			}
		})
	}
}
