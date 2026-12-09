// SPDX-License-Identifier:Apache-2.0

package frr

import "testing"

func TestConfigToDumpRetractsNeighborPasswords(t *testing.T) {
	config := &frrConfig{
		Routers: []*routerConfig{
			{
				Neighbors: []*neighborConfig{
					{Addr: "10.2.2.254", Password: "neighborpassword"},
				},
			},
		},
	}

	dumped := configToDump(config)
	if got := dumped.Routers[0].Neighbors[0].Password; got != "<retracted>" {
		t.Fatalf("expected the neighbor password to be retracted, got %q", got)
	}
	if got := config.Routers[0].Neighbors[0].Password; got != "neighborpassword" {
		t.Fatalf("expected the original config to be left untouched, got %q", got)
	}
	if configToDump(nil) != nil {
		t.Fatal("expected a nil config to dump to nil")
	}
}
