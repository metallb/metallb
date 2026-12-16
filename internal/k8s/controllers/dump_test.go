// SPDX-License-Identifier:Apache-2.0

package controllers

import (
	"strings"
	"testing"

	metallbv1beta2 "go.universe.tf/metallb/api/v1beta2"
	"go.universe.tf/metallb/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func TestDumpClusterResourcesRetractsPasswords(t *testing.T) {
	resources := &config.ClusterResources{
		Peers: []metallbv1beta2.BGPPeer{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "peer1",
					Annotations: map[string]string{
						corev1.LastAppliedConfigAnnotation: `{"spec":{"password":"inlinepassword"}}`,
						"other":                            "keepme",
					},
				},
				Spec: metallbv1beta2.BGPPeerSpec{
					Password: "inlinepassword",
				},
			},
		},
		PasswordSecrets: map[string]corev1.Secret{
			"secret1": {
				ObjectMeta: metav1.ObjectMeta{
					Name: "secret1",
					Annotations: map[string]string{
						corev1.LastAppliedConfigAnnotation: `{"stringData":{"password":"secretpassword"}}`,
					},
				},
				Data: map[string][]byte{"password": []byte("secretpassword")},
			},
		},
	}

	dumped := dumpClusterResources(resources)
	for _, password := range []string{"inlinepassword", "secretpassword"} {
		if strings.Contains(dumped, password) {
			t.Fatalf("password %q found in the dump: %s", password, dumped)
		}
	}
	if !strings.Contains(dumped, "keepme") {
		t.Fatalf("expected the other annotations to be kept: %s", dumped)
	}
	if _, ok := resources.Peers[0].Annotations[corev1.LastAppliedConfigAnnotation]; !ok {
		t.Fatal("expected the original peer to be left untouched")
	}
	if _, ok := resources.PasswordSecrets["secret1"].Annotations[corev1.LastAppliedConfigAnnotation]; !ok {
		t.Fatal("expected the original secret to be left untouched")
	}
}
