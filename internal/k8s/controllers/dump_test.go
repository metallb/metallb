// SPDX-License-Identifier:Apache-2.0

package controllers

import (
	"strings"
	"testing"

	"go.universe.tf/metallb/internal/config"
)

func TestDumpConfigRetractsPeerPasswords(t *testing.T) {
	cfg := &config.Config{
		Peers: map[string]*config.Peer{
			"peer1": {
				Name:           "peer1",
				Password:       "inlinepassword",
				SecretPassword: "secretpassword",
			},
		},
	}

	dumped := dumpConfig(cfg)
	for _, password := range []string{"inlinepassword", "secretpassword"} {
		if strings.Contains(dumped, password) {
			t.Fatalf("password %q found in the dump: %s", password, dumped)
		}
	}
	if cfg.Peers["peer1"].SecretPassword != "secretpassword" {
		t.Fatal("expected the original config to be left untouched")
	}
}
