// SPDX-License-Identifier:Apache-2.0

package config

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.universe.tf/metallb/api/v1beta1"
	"go.universe.tf/metallb/api/v1beta2"
	"go.universe.tf/metallb/internal/bgp/community"
	"go.universe.tf/metallb/internal/ipfamily"
	"go4.org/netipx"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

func selector(s string) labels.Selector {
	ret, err := labels.Parse(s)
	if err != nil {
		panic(err)
	}
	return ret
}

func TestPeerFromCRNormalizesRouterID(t *testing.T) {
	tests := []struct {
		name     string
		routerID string
		want     netip.Addr
	}{
		{
			name:     "IPv4-mapped router ID",
			routerID: "::ffff:192.0.2.1",
			want:     netip.MustParseAddr("192.0.2.1"),
		},
		{
			name: "omitted router ID remains unset",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			peer, err := peerFromCR(v1beta2.BGPPeer{
				ObjectMeta: metav1.ObjectMeta{Name: "peer"},
				Spec: v1beta2.BGPPeerSpec{
					MyASN:    64512,
					ASN:      64513,
					Address:  "192.0.2.2",
					RouterID: test.routerID,
				},
			}, nil, false)
			if err != nil {
				t.Fatalf("peerFromCR() error = %v", err)
			}
			if peer.RouterID != test.want {
				t.Errorf("peerFromCR() RouterID = %v, want %v", peer.RouterID, test.want)
			}
		})
	}
}

func TestParse(t *testing.T) {
	testAdvName := "testAdv"
	testPoolName := "testPool"
	testPool := v1beta1.IPAddressPool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec: v1beta1.IPAddressPoolSpec{
			Addresses: []string{
				"10.20.0.0/16",
			},
		},
	}
	tests := []struct {
		desc string
		crs  ClusterResources
		opts ForOptions
		want *Config
	}{
		{
			desc: "empty config",
			crs:  ClusterResources{},
			want: &Config{
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "config using all features",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:                 42,
							ASN:                   142,
							Address:               "1.2.3.4",
							Port:                  1179,
							HoldTime:              ptr.To(metav1.Duration{Duration: 180 * time.Second}),
							ConnectTime:           ptr.To(metav1.Duration{Duration: time.Second}),
							RouterID:              "10.20.30.40",
							SrcAddress:            "10.20.30.40",
							EnableGracefulRestart: true,
							EBGPMultiHop:          true,
							VRFName:               "foo",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer2",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:                 100,
							ASN:                   200,
							Address:               "2.3.4.5",
							EnableGracefulRestart: false,
							EBGPMultiHop:          false,
							ConnectTime:           ptr.To(metav1.Duration{Duration: time.Second}),
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"foo": "bar",
									},
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      "bar",
											Operator: "In",
											Values:   []string{"quux"},
										},
									},
								},
							},
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
								"10.50.0.0/24",
							},
							AvoidBuggyIPs: true,
							AutoAssign:    ptr.To(false),
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool2",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/8",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool3",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"40.0.0.0/25",
								"40.0.0.150-40.0.0.200",
								"40.0.0.210 - 40.0.0.240",
								"40.0.0.250 - 40.0.0.250",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool4",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"2001:db8::/64",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							AsPathPrepend:     uint8(3),
							Communities:       []string{"bar"},
							IPAddressPools:    []string{"pool1"},
							Peers:             []string{"peer1"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv2",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength:   ptr.To[int32](24),
							AggregationLengthV6: ptr.To[int32](64),
							IPAddressPools:      []string{"pool1"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"pool2"},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							IPAddressPools: []string{"pool3"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv2",
						},
					},
				},
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "64512:1234",
								},
							},
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:                  "peer1",
						MyASN:                 42,
						ASN:                   142,
						Addr:                  netip.MustParseAddr("1.2.3.4"),
						SrcAddr:               netip.MustParseAddr("10.20.30.40"),
						Port:                  1179,
						HoldTime:              ptr.To(180 * time.Second),
						KeepaliveTime:         ptr.To(60 * time.Second),
						ConnectTime:           ptr.To(time.Second),
						RouterID:              netip.MustParseAddr("10.20.30.40"),
						NodeSelectors:         []labels.Selector{labels.Everything()},
						EnableGracefulRestart: true,
						EBGPMultiHop:          true,
						VRF:                   "foo",
					},
					"peer2": {
						Name:                  "peer2",
						MyASN:                 100,
						ASN:                   200,
						Addr:                  netip.MustParseAddr("2.3.4.5"),
						ConnectTime:           ptr.To(time.Second),
						NodeSelectors:         []labels.Selector{selector("bar in (quux),foo=bar")},
						EnableGracefulRestart: false,
						EBGPMultiHop:          false,
					},
				},
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:          "pool1",
						CIDR:          []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("10.50.0.0/24")},
						AvoidBuggyIPs: true,
						AutoAssign:    false,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           100,
								AsPathPrepend:       3,
								Communities: func() map[community.BGPCommunity]bool {
									c, _ := community.New("64512:1234")
									return map[community.BGPCommunity]bool{
										c: true,
									}
								}(),
								Nodes: map[string]bool{},
								Peers: []string{"peer1"},
							},
							{
								Name:                "adv2",
								AggregationLength:   24,
								AggregationLengthV6: 64,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
						L2Advertisements: []*L2Advertisement{{
							Nodes:         map[string]bool{},
							AllInterfaces: true,
						}},
					},
					"pool2": {
						Name:       "pool2",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("30.0.0.0/8")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv3",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
						L2Advertisements: []*L2Advertisement{{
							Nodes:         map[string]bool{},
							AllInterfaces: true,
						}},
					},
					"pool3": {
						Name: "pool3",
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("40.0.0.0/25"),
							netip.MustParsePrefix("40.0.0.150/31"),
							netip.MustParsePrefix("40.0.0.152/29"),
							netip.MustParsePrefix("40.0.0.160/27"),
							netip.MustParsePrefix("40.0.0.192/29"),
							netip.MustParsePrefix("40.0.0.200/32"),
							netip.MustParsePrefix("40.0.0.210/31"),
							netip.MustParsePrefix("40.0.0.212/30"),
							netip.MustParsePrefix("40.0.0.216/29"),
							netip.MustParsePrefix("40.0.0.224/28"),
							netip.MustParsePrefix("40.0.0.240/32"),
							netip.MustParsePrefix("40.0.0.250/32"),
						},
						L2Advertisements: []*L2Advertisement{{
							Nodes:         map[string]bool{},
							AllInterfaces: true,
						}},
						AutoAssign: true,
					},
					"pool4": {
						Name: "pool4",
						CIDR: []netip.Prefix{netip.MustParsePrefix("2001:db8::/64")},
						L2Advertisements: []*L2Advertisement{{
							Nodes:         map[string]bool{},
							AllInterfaces: true,
						}},
						AutoAssign: true,
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},

		{
			desc: "ip address pool with namespace selection",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
								"10.50.0.0/24",
							},
							AvoidBuggyIPs: true,
							AutoAssign:    ptr.To(false),
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 1,
								Namespaces: []string{"test-ns1"}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool2",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 2,
								NamespaceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"team": "metallb"}}}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool3",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"40.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 3,
								NamespaceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"team": "red"}}}},
						},
					},
				},
				Namespaces: []corev1.Namespace{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test-ns1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "test-ns2",
							Labels: map[string]string{"team": "metallb"},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:               "pool1",
						CIDR:               []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("10.50.0.0/24")},
						AvoidBuggyIPs:      true,
						AutoAssign:         false,
						ServiceAllocations: &ServiceAllocation{Priority: 1, Namespaces: sets.Set[string]{"test-ns1": {}}},
					},
					"pool2": {
						Name:               "pool2",
						CIDR:               []netip.Prefix{netip.MustParsePrefix("30.0.0.0/8")},
						AutoAssign:         true,
						ServiceAllocations: &ServiceAllocation{Priority: 2, Namespaces: sets.Set[string]{"test-ns2": {}}},
					},
					"pool3": {
						Name:               "pool3",
						CIDR:               []netip.Prefix{netip.MustParsePrefix("40.0.0.0/8")},
						AutoAssign:         true,
						ServiceAllocations: &ServiceAllocation{Priority: 3, Namespaces: sets.Set[string]{}},
					},
				},
					ByNamespace: map[string][]string{"test-ns1": {"pool1"}, "test-ns2": {"pool2"}},
				},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "ip address pool with duplicate namespace selection",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
								"10.50.0.0/24",
							},
							AvoidBuggyIPs: true,
							AutoAssign:    ptr.To(false),
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 1,
								Namespaces: []string{"test-ns1", "test-ns1"}},
						},
					},
				},
				Namespaces: []corev1.Namespace{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test-ns1",
						},
					},
				},
			},
		},

		{
			desc: "ip address pool with duplicate namespace selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
								"10.50.0.0/24",
							},
							AvoidBuggyIPs: true,
							AutoAssign:    ptr.To(false),
							AllocateTo: &v1beta1.ServiceAllocation{
								Priority: 1,
								NamespaceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"foo": "bar"}},
									{MatchLabels: map[string]string{"foo": "bar"}}},
							},
						},
					},
				},
				Namespaces: []corev1.Namespace{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "test-ns1",
							Labels: map[string]string{"foo": "bar"},
						},
					},
				},
			},
		},

		{
			desc: "ip address pool with service selection",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 2,
								ServiceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"team": "metallb"}}}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool2",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"40.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 3,
								ServiceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"team": "red"}}}},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:               "pool1",
						CIDR:               []netip.Prefix{netip.MustParsePrefix("30.0.0.0/8")},
						AutoAssign:         true,
						ServiceAllocations: &ServiceAllocation{Priority: 2, ServiceSelectors: []labels.Selector{selector("team=metallb")}},
					},
					"pool2": {
						Name:               "pool2",
						CIDR:               []netip.Prefix{netip.MustParsePrefix("40.0.0.0/8")},
						AutoAssign:         true,
						ServiceAllocations: &ServiceAllocation{Priority: 3, ServiceSelectors: []labels.Selector{selector("team=red")}},
					},
				},
					ByServiceSelector: []string{"pool1", "pool2"}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "ip address pool with duplicate service selection",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 2,
								ServiceSelectors: []metav1.LabelSelector{{MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "foo",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{"bar", "bar"},
									},
								}}}},
						},
					},
				},
			},
		},

		{
			desc: "ip address pool with namespace and service selection",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 2,
								Namespaces:       []string{"test-ns1"},
								ServiceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"testsvc-1": "1"}}}},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool2",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"40.0.0.0/8",
							},
							AllocateTo: &v1beta1.ServiceAllocation{Priority: 3,
								NamespaceSelectors: []metav1.LabelSelector{{MatchLabels: map[string]string{"team": "metallb"}}},
								ServiceSelectors:   []metav1.LabelSelector{{MatchLabels: map[string]string{"testsvc-2": "2"}}}},
						},
					},
				},
				Namespaces: []corev1.Namespace{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test-ns1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "test-ns2",
							Labels: map[string]string{"team": "metallb"},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("30.0.0.0/8")},
						AutoAssign: true,
						ServiceAllocations: &ServiceAllocation{Priority: 2, Namespaces: sets.New("test-ns1"),
							ServiceSelectors: []labels.Selector{selector("testsvc-1=1")}},
					},
					"pool2": {
						Name:       "pool2",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("40.0.0.0/8")},
						AutoAssign: true,
						ServiceAllocations: &ServiceAllocation{Priority: 3, Namespaces: sets.New("test-ns2"),
							ServiceSelectors: []labels.Selector{selector("testsvc-2=2")}},
					},
				},
					ByNamespace:       map[string][]string{"test-ns1": {"pool1"}, "test-ns2": {"pool2"}},
					ByServiceSelector: []string{"pool1", "pool2"}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "ip address pool with only priority",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
								"10.50.0.0/24",
							},
							AvoidBuggyIPs: true,
							AutoAssign:    ptr.To(false),
							AllocateTo:    &v1beta1.ServiceAllocation{Priority: 1},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{
					ByName: map[string]*Pool{
						"pool1": {
							Name:               "pool1",
							CIDR:               []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("10.50.0.0/24")},
							AvoidBuggyIPs:      true,
							AutoAssign:         false,
							ServiceAllocations: &ServiceAllocation{Priority: 1, ServiceSelectors: []labels.Selector{labels.Everything()}},
						},
					},
					ByServiceSelector: []string{"pool1"},
				},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "peer-only",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},

		{
			desc: "invalid peer-address",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.400",
						},
					},
				},
			},
		},

		{
			desc: "invalid my-asn",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
			},
		},
		{
			desc: "invalid peer-asn",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							Address: "1.2.3.4",
						},
					},
				},
			},
		},
		{
			desc: "invalid ebgp-multihop",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:        42,
							ASN:          42,
							Address:      "1.2.3.4",
							EBGPMultiHop: true,
						},
					},
				},
			},
		},
		{
			desc: "invalid interface with newline",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:     42,
							ASN:       142,
							Interface: "eth0\nrouter bgp 666",
						},
					},
				},
			},
		},
		{
			desc: "invalid password with newline",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    42,
							ASN:      142,
							Address:  "1.2.3.4",
							Password: "password\n",
						},
					},
				},
			},
		},
		{
			desc: "invalid password secret with newline",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     142,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{
								Name:      "bgpsecret",
								Namespace: "metallb-system",
							},
						},
					},
				},
				PasswordSecrets: map[string]corev1.Secret{
					"bgpsecret": {
						Type: corev1.SecretTypeBasicAuth,
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bgpsecret",
							Namespace: "metallb-system",
						},
						Data: map[string][]byte{"password": []byte("nopass\n")},
					},
				},
			},
		},
		{
			desc: "invalid VRF name with newline",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     142,
							Address: "1.2.3.4",
							VRFName: "vrf\n",
						},
					},
				},
			},
		},
		{
			desc: "invalid interface with carriage return",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:     42,
							ASN:       142,
							Interface: "eth0\rrouter bgp 666",
						},
					},
				},
			},
		},
		{
			desc: "invalid password with carriage return",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    42,
							ASN:      142,
							Address:  "1.2.3.4",
							Password: "password\r",
						},
					},
				},
			},
		},
		{
			desc: "invalid password secret with carriage return",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     142,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{
								Name:      "bgpsecret",
								Namespace: "metallb-system",
							},
						},
					},
				},
				PasswordSecrets: map[string]corev1.Secret{
					"bgpsecret": {
						Type: corev1.SecretTypeBasicAuth,
						ObjectMeta: metav1.ObjectMeta{
							Name:      "bgpsecret",
							Namespace: "metallb-system",
						},
						Data: map[string][]byte{"password": []byte("nopass\r")},
					},
				},
			},
		},
		{
			desc: "invalid VRF name with carriage return",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "peer1",
							Namespace: "metallb-system",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     142,
							Address: "1.2.3.4",
							VRFName: "vrf\r",
						},
					},
				},
			},
		},
		{
			desc: "invalid keepalivetime larger than holdtime",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:         42,
							ASN:           42,
							Address:       "1.2.3.4",
							HoldTime:      ptr.To(metav1.Duration{Duration: 30 * time.Second}),
							KeepaliveTime: ptr.To(metav1.Duration{Duration: 90 * time.Second}),
						},
					},
				},
			},
		},

		{
			desc: "invalid hold time (too short)",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    42,
							ASN:      42,
							Address:  "1.2.3.4",
							HoldTime: ptr.To(metav1.Duration{Duration: time.Second}),
						},
					},
				},
			},
		},
		{
			desc: "peer with holdtime only",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    42,
							ASN:      42,
							Address:  "1.2.3.4",
							HoldTime: ptr.To(metav1.Duration{Duration: 180 * time.Second}),
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						HoldTime:      ptr.To(180 * time.Second),
						KeepaliveTime: ptr.To(60 * time.Second),
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "peer with keepalive only",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:         42,
							ASN:           42,
							Address:       "1.2.3.4",
							KeepaliveTime: ptr.To(metav1.Duration{Duration: 60 * time.Second}),
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						HoldTime:      ptr.To(180 * time.Second),
						KeepaliveTime: ptr.To(60 * time.Second),
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "peer with zero hold/keepalive timers",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:         42,
							ASN:           42,
							Address:       "1.2.3.4",
							HoldTime:      ptr.To(metav1.Duration{Duration: 0 * time.Second}),
							KeepaliveTime: ptr.To(metav1.Duration{Duration: 0 * time.Second}),
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						HoldTime:      ptr.To(0 * time.Second),
						KeepaliveTime: ptr.To(0 * time.Second),
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "peer without hold/keepalive timers",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "invalid RouterID",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    42,
							ASN:      42,
							Address:  "1.2.3.4",
							RouterID: "oh god how do I BGP",
						},
					},
				},
			},
		},
		{
			desc: "empty node selector (select everything)",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "invalid expression node selector (missing key)",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"foo": "bar",
									},
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Operator: "In",
											Values:   []string{"quux"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "invalid expression node selector (missing operator)",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"foo": "bar",
									},
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:    "bar",
											Values: []string{"quux"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "invalid expression node selector (invalid operator)",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"foo": "bar",
									},
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      "bar",
											Operator: "surrounds",
											Values:   []string{"quux"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "duplicate values node selector match expression",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:        100,
							ASN:          200,
							Address:      "2.3.4.5",
							EBGPMultiHop: false,
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"foo": "bar",
									},
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      "bar",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{"quux", "quux"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "duplicate peers",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
			},
		},
		{
			desc: "no pool name",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{},
				},
			},
		},
		{
			desc: "address pool with no address",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec:       v1beta1.IPAddressPoolSpec{},
					},
				},
			},
		},
		{
			desc: "address pool with no protocol",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
					},
				},
			},
		},
		{
			desc: "invalid pool CIDR",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"100.200.300.400/24",
							},
						},
					},
				},
			},
		},
		{
			desc: "invalid pool CIDR prefix length",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/33",
							},
						},
					},
				},
			},
		},
		{
			desc: "invalid pool CIDR, first address of the range is after the second",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.10-1.2.3.1",
							},
						},
					},
				},
			},
		},
		{
			desc: "simple advertisement",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv3",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "advertisement with default BGP settings",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv3",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "bad aggregation length (too long)",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.10-1.2.3.1",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](34),
						},
					},
				},
			},
		},
		{
			desc: "bad aggregation length (incompatible with CIDR)",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
								"1.2.3.0/28",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](26),
						},
					},
				},
			},
		},
		{
			desc: "different local pref - same peers and nodes",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 100,
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 200,
						},
					},
				},
			},
		},
		{
			desc: "different local pref - different ipv4 aggregation length",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref:         100,
							AggregationLength: ptr.To[int32](24),
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 200,
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   24,
								AggregationLengthV6: 128,
								LocalPref:           100,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           200,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "different local pref - different aggregation lengths",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref:           100,
							AggregationLength:   ptr.To[int32](24),
							AggregationLengthV6: ptr.To[int32](120),
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 200,
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   24,
								AggregationLengthV6: 120,
								LocalPref:           100,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           200,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "different local pref - same peers & different nodes",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "node1",
							Labels: map[string]string{"node": "node1"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "node2",
							Labels: map[string]string{"node": "node2"},
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 100,
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"node": "node1"},
								},
							},
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 200,
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"node": "node2"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           100,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           200,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "different local pref - different peers & same nodes",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 100,
							Peers:     []string{"peer1"},
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref: 200,
							Peers:     []string{"peer2"},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           100,
								Peers:               []string{"peer1"},
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           200,
								Peers:               []string{"peer2"},
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "different as path prepend - same peers and nodes",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 2,
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 5,
						},
					},
				},
			},
		},
		{
			desc: "different as path prepend - different ipv4 aggregation length",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend:     3,
							AggregationLength: ptr.To[int32](24),
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 4,
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   24,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       3,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       4,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "different as path prepend - different aggregation lengths (dualstack)",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
								"2001:db8::/64",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend:       3,
							AggregationLength:   ptr.To[int32](24),
							AggregationLengthV6: ptr.To[int32](120),
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 4,
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
							netip.MustParsePrefix("2001:db8::/64"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   24,
								AggregationLengthV6: 120,
								LocalPref:           0,
								AsPathPrepend:       3,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       4,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "different as path prepend - same peers & different nodes",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "node1",
							Labels: map[string]string{"node": "node1"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "node2",
							Labels: map[string]string{"node": "node2"},
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 4,
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"node": "node1"},
								},
							},
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 5,
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"node": "node2"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       4,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       5,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "different as path prepend - different peers & same nodes",
			crs: ClusterResources{
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node1",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "node2",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.30.40/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 4,
							Peers:         []string{"peer1"},
						},
					},
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AsPathPrepend: 5,
							Peers:         []string{"peer2"},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("10.20.30.0/24"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       4,
								Peers:               []string{"peer1"},
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
							{
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           0,
								AsPathPrepend:       5,
								Peers:               []string{"peer2"},
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"node1": true, "node2": true},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},

		{
			desc: "aggregation length by range",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"3.3.3.2-3.3.3.254",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](26),
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR: []netip.Prefix{
							netip.MustParsePrefix("3.3.3.2/31"),
							netip.MustParsePrefix("3.3.3.4/30"),
							netip.MustParsePrefix("3.3.3.8/29"),
							netip.MustParsePrefix("3.3.3.16/28"),
							netip.MustParsePrefix("3.3.3.32/27"),
							netip.MustParsePrefix("3.3.3.64/26"),
							netip.MustParsePrefix("3.3.3.128/26"),
							netip.MustParsePrefix("3.3.3.192/27"),
							netip.MustParsePrefix("3.3.3.224/28"),
							netip.MustParsePrefix("3.3.3.240/29"),
							netip.MustParsePrefix("3.3.3.248/30"),
							netip.MustParsePrefix("3.3.3.252/31"),
							netip.MustParsePrefix("3.3.3.254/32"),
						},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								AggregationLength:   26,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "aggregation length by range, too wide",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"3.3.3.2-3.3.3.254",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](24),
						},
					},
				},
			},
		},
		{
			desc: "duplicate ip address pools - in L2 adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.L2AdvertisementSpec{
							IPAddressPools: []string{testPoolName, testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "duplicate ip address pools - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{testPoolName, testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "duplicate peers - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{testPoolName},
							Peers:          []string{"peer1", "peer1"},
						},
					},
				},
			},
		},
		{
			desc: "bad community literal (wrong format) - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							Communities:    []string{"1234"},
							IPAddressPools: []string{testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "bad community literal (asn part doesn't fit) - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							Communities:    []string{"99999999:1"},
							IPAddressPools: []string{testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "bad community literal (community# part doesn't fit) - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							Communities:    []string{"1:99999999"},
							IPAddressPools: []string{testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "bad community ref (unknown ref) - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							Communities:    []string{"community"},
							IPAddressPools: []string{testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "duplicate community literal - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{testPool},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: testAdvName},
						Spec: v1beta1.BGPAdvertisementSpec{
							Communities:    []string{"1234:5678", "1234:5678"},
							IPAddressPools: []string{testPoolName},
						},
					},
				},
			},
		},
		{
			desc: "bad community literal (wrong format) - in the community CR",
			crs: ClusterResources{
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "1234",
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "bad community literal (asn part doesn't fit) - in the community CR",
			crs: ClusterResources{
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "99999999:1",
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "bad community literal (community# part doesn't fit) - in the community CR",
			crs: ClusterResources{
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "1:99999999",
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "duplicate communities definition (in 2 different crs)",
			crs: ClusterResources{
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community1",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "1234:5678",
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community2",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "1234:5678",
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "duplicate communities definition (in the same cr)",
			crs: ClusterResources{
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "1234:5678",
								},
								{
									Name:  "bar",
									Value: "1234:5678",
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "duplicate pool definition",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec:       v1beta1.IPAddressPoolSpec{},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool2"},
						Spec:       v1beta1.IPAddressPoolSpec{},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec:       v1beta1.IPAddressPoolSpec{},
					},
				},
			},
		},
		{
			desc: "duplicate CIDRs",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								" 10.0.0.0/8",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool2"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								" 10.0.0.0/8",
							},
						},
					},
				},
			},
		},
		{
			desc: "overlapping CIDRs",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								" 10.0.0.0/8",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool2"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.0.0.0/16",
							},
						},
					},
				},
			},
		},
		{
			desc: "Session with default BFD Profile",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							ASN:        42,
							Address:    "1.2.3.4",
							BFDProfile: "default",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "default",
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						BFDProfile:    "default",
					},
				},
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv3",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{
					"default": {
						Name: "default",
					},
				},
			},
		},
		{
			desc: "BGP Peer with both password and secret ref set",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    42,
							ASN:      42,
							Address:  "1.2.3.4",
							Password: "nopass",
							PasswordSecret: corev1.SecretReference{Name: "nosecret",
								Namespace: "metallb-system"},
						},
					},
				},
			},
		},
		{
			desc: "BGP Peer with invalid secret type",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{Name: "bgpsecret",
								Namespace: "metallb-system"},
						},
					},
				},
				PasswordSecrets: map[string]corev1.Secret{
					"bgpsecret": {Type: corev1.SecretTypeOpaque, ObjectMeta: metav1.ObjectMeta{Name: "bgpsecret", Namespace: "metallb-system"}},
				},
			},
		},
		{
			desc: "BGP Peer without password set in the secret",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{Name: "bgpsecret",
								Namespace: "metallb-system"},
						},
					},
				},
				PasswordSecrets: map[string]corev1.Secret{
					"bgpsecret": {Type: corev1.SecretTypeBasicAuth, ObjectMeta: metav1.ObjectMeta{Name: "bgpsecret", Namespace: "metallb-system"}},
				},
			},
		},
		{
			desc: "BGP Peer with a valid secret",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Port:    179,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{Name: "bgpsecret",
								Namespace: "metallb-system"},
						},
					},
				},
				PasswordSecrets: map[string]corev1.Secret{
					"bgpsecret": {Type: corev1.SecretTypeBasicAuth, ObjectMeta: metav1.ObjectMeta{Name: "bgpsecret", Namespace: "metallb-system"},
						Data: map[string][]byte{"password": []byte("nopass")}},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:           "peer1",
						MyASN:          42,
						ASN:            42,
						Addr:           netip.MustParseAddr("1.2.3.4"),
						Port:           179,
						NodeSelectors:  []labels.Selector{labels.Everything()},
						BFDProfile:     "",
						SecretPassword: "nopass",
						PasswordRef: corev1.SecretReference{
							Name:      "bgpsecret",
							Namespace: "metallb-system",
						},
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "BGP Peer with unavailable secret ref",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{Name: "nosecret",
								Namespace: "metallb-system"},
						},
					},
				},
			},
		},
		{
			desc: "BGP Peer with secret ref and frrk8s secret passthrough skips resolution even when secret exists",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Port:    179,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{Name: "bgpsecret",
								Namespace: "frr-k8s-external"},
						},
					},
				},
				PasswordSecrets: map[string]corev1.Secret{
					"bgpsecret": {Type: corev1.SecretTypeBasicAuth, ObjectMeta: metav1.ObjectMeta{Name: "bgpsecret", Namespace: "metallb-system"},
						Data: map[string][]byte{"password": []byte("shouldnotresolve")}},
				},
			},
			opts: ForOptions{FRRK8sSecretPassthrough: true},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						Port:          179,
						NodeSelectors: []labels.Selector{labels.Everything()},
						PasswordRef: corev1.SecretReference{
							Name:      "bgpsecret",
							Namespace: "frr-k8s-external",
						},
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "BGP Peer with secret ref and frrk8s secret passthrough",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Port:    179,
							Address: "1.2.3.4",
							PasswordSecret: corev1.SecretReference{Name: "bgpsecret",
								Namespace: "frr-k8s-external"},
						},
					},
				},
			},
			opts: ForOptions{FRRK8sSecretPassthrough: true},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						Port:          179,
						NodeSelectors: []labels.Selector{labels.Everything()},
						PasswordRef: corev1.SecretReference{
							Name:      "bgpsecret",
							Namespace: "frr-k8s-external",
						},
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "Peer with non existing BFD Profile",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							ASN:        42,
							Address:    "1.2.3.4",
							BFDProfile: "default",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
					},
				},
			},
		},
		{
			desc: "Multiple BFD Profiles with the same name",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "default",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "foo",
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "foo",
						},
					},
				},
			},
		},
		{
			desc: "Session with nondefault BFD Profile",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "nondefault",
						},
						Spec: v1beta1.BFDProfileSpec{
							ReceiveInterval:  ptr.To(uint32(50)),
							TransmitInterval: ptr.To(uint32(51)),
							DetectMultiplier: ptr.To(uint32(52)),
							EchoInterval:     ptr.To(uint32(54)),
							EchoMode:         ptr.To(true),
							PassiveMode:      ptr.To(true),
							MinimumTTL:       ptr.To(uint32(55)),
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv3",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{
					"nondefault": {
						Name:             "nondefault",
						ReceiveInterval:  ptr.To(uint32(50)),
						DetectMultiplier: ptr.To(uint32(52)),
						TransmitInterval: ptr.To(uint32(51)),
						EchoInterval:     ptr.To(uint32(54)),
						MinimumTTL:       ptr.To(uint32(55)),
						EchoMode:         true,
						PassiveMode:      true,
					},
				},
				Peers: map[string]*Peer{},
			},
		},
		{
			desc: "BFD Profile with too low receive interval",
			crs: ClusterResources{

				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "default",
						},
						Spec: v1beta1.BFDProfileSpec{
							ReceiveInterval: ptr.To(uint32(2)),
						},
					},
				},
			},
		},
		{
			desc: "BFD Profile with too high receive interval",
			crs: ClusterResources{

				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "default",
						},
						Spec: v1beta1.BFDProfileSpec{
							ReceiveInterval: ptr.To(uint32(90000)),
						},
					},
				},
			},
		},
		{
			desc: "Session with ipv6 and bfd echo mode",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"fc00:f853:0ccd:e793::/64",
							},
						},
					},
				},
				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "nondefault",
						},
						Spec: v1beta1.BFDProfileSpec{
							ReceiveInterval:  ptr.To(uint32(50)),
							TransmitInterval: ptr.To(uint32(51)),
							DetectMultiplier: ptr.To(uint32(52)),
							EchoInterval:     ptr.To(uint32(54)),
							EchoMode:         ptr.To(true),
							PassiveMode:      ptr.To(true),
							MinimumTTL:       ptr.To(uint32(55)),
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
					},
				},
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:        42,
							ASN:          142,
							Address:      "1.2.3.4",
							Port:         1179,
							HoldTime:     ptr.To(metav1.Duration{Duration: 180 * time.Second}),
							RouterID:     "10.20.30.40",
							SrcAddress:   "10.20.30.40",
							EBGPMultiHop: true,
							BFDProfile:   "nondefault",
						},
					},
				},
			},
		},
		{
			desc: "Session with ipv4 and bfd echo mode",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				BFDProfiles: []v1beta1.BFDProfile{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "with-echo",
						},
						Spec: v1beta1.BFDProfileSpec{
							EchoMode: ptr.To(true),
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv",
						},
					},
				},
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							ASN:        142,
							Address:    "1.2.3.4",
							Port:       1179,
							BFDProfile: "with-echo",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           142,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						Port:          1179,
						NodeSelectors: []labels.Selector{labels.Everything()},
						BFDProfile:    "with-echo"},
				},
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{
					"with-echo": {
						Name:     "with-echo",
						EchoMode: true,
					},
				},
			},
		},
		{
			desc: "config IPAddressPool with large communities CR",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:        42,
							ASN:          142,
							Address:      "1.2.3.4",
							Port:         1179,
							HoldTime:     ptr.To(metav1.Duration{Duration: 180 * time.Second}),
							RouterID:     "10.20.30.40",
							SrcAddress:   "10.20.30.40",
							EBGPMultiHop: true,
							VRFName:      "foo",
						},
					},
				},
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
								"10.50.0.0/24",
							},
							AvoidBuggyIPs: true,
							AutoAssign:    ptr.To(false),
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							Communities:       []string{"bar"},
							IPAddressPools:    []string{"pool1"},
							Peers:             []string{"peer1"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv2",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength:   ptr.To[int32](24),
							AggregationLengthV6: ptr.To[int32](64),
							IPAddressPools:      []string{"pool1"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv3",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"pool2"},
						},
					},
				},
				Communities: []v1beta1.Community{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "community",
						},
						Spec: v1beta1.CommunitySpec{
							Communities: []v1beta1.CommunityAlias{
								{
									Name:  "bar",
									Value: "large:123:64512:1234",
								},
							},
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           142,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						SrcAddr:       netip.MustParseAddr("10.20.30.40"),
						Port:          1179,
						HoldTime:      ptr.To(180 * time.Second),
						KeepaliveTime: ptr.To(60 * time.Second),
						RouterID:      netip.MustParseAddr("10.20.30.40"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  true,
						VRF:           "foo",
					},
				},
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:          "pool1",
						CIDR:          []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16"), netip.MustParsePrefix("10.50.0.0/24")},
						AvoidBuggyIPs: true,
						AutoAssign:    false,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           100,
								Communities: func() map[community.BGPCommunity]bool {
									c, _ := community.New("large:123:64512:1234")
									return map[community.BGPCommunity]bool{
										c: true,
									}
								}(),
								Nodes: map[string]bool{},
								Peers: []string{"peer1"},
							},
							{
								Name:                "adv2",
								AggregationLength:   24,
								AggregationLengthV6: 64,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "use ip pool selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool1",
							Labels: map[string]string{"test": "pool1"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool2",
							Labels: map[string]string{"test": "pool2"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/16",
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv2",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(200),
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "pool2",
									},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           100,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
						L2Advertisements: []*L2Advertisement{{
							Nodes:         map[string]bool{},
							AllInterfaces: true,
						}},
					},
					"pool2": {
						Name:       "pool2",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("30.0.0.0/16")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv2",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           200,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
							},
						},
						L2Advertisements: nil,
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "specify interfaces",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool1",
							Labels: map[string]string{"test": "pool1"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
							},
							Interfaces: []string{"eth0"},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
						AutoAssign: true,
						L2Advertisements: []*L2Advertisement{{
							Nodes:         map[string]bool{},
							AllInterfaces: false,
							Interfaces:    []string{"eth0"},
						}},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "use duplicate match labels in ip pool selectors - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool1",
							Labels: map[string]string{"test": "pool1"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "use duplicate match expression in ip pool selector - in BGP adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool1",
							Labels: map[string]string{"test": "pool1"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      "test",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{"pool1", "pool1"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "use duplicate ip pool selectors - in L2 adv",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool1",
							Labels: map[string]string{"test": "pool1"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
								{
									MatchLabels: map[string]string{
										"test": "pool1",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			desc: "use non existent label for ip pool selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool1",
							Labels: map[string]string{"test": "pool1"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   "pool2",
							Labels: map[string]string{"test": "pool2"},
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/16",
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "do-not-select-pool",
									},
								},
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "do-not-select-pool",
									},
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv2",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(200),
							IPAddressPoolSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"test": "do-not-select-pool",
									},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:              "pool1",
						CIDR:              []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
						AutoAssign:        true,
						BGPAdvertisements: nil,
						L2Advertisements:  nil,
					},
					"pool2": {
						Name:              "pool2",
						CIDR:              []netip.Prefix{netip.MustParsePrefix("30.0.0.0/16")},
						AutoAssign:        true,
						BGPAdvertisements: nil,
						L2Advertisements:  nil,
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "use node selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool2",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"30.0.0.0/16",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"pool1"},
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"second": "true",
									},
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv2",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"pool2"},
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"first": "true",
									},
								},
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"first": "true",
									},
								},
							},
							IPAddressPools: []string{"pool1"},
						},
					},
				},
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "first",
							Labels: map[string]string{
								"first": "true",
							},
						},
					}, {
						ObjectMeta: metav1.ObjectMeta{
							Name: "second",
							Labels: map[string]string{
								"second": "true",
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"second": true},
							},
						},
						L2Advertisements: []*L2Advertisement{{
							Nodes: map[string]bool{
								"first": true,
							},
							AllInterfaces: true,
						}},
					},
					"pool2": {
						Name:       "pool2",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("30.0.0.0/16")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv2",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{"first": true},
							},
						},
						L2Advertisements: nil,
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "use duplicate match labels in node selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"pool1"},
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"second": "true",
									},
								},
								{
									MatchLabels: map[string]string{
										"second": "true",
									},
								},
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{
										"first": "true",
									},
								},
								{
									MatchLabels: map[string]string{
										"first": "true",
									},
								},
							},
							IPAddressPools: []string{"pool1"},
						},
					},
				},
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "first",
							Labels: map[string]string{
								"first": "true",
							},
						},
					}, {
						ObjectMeta: metav1.ObjectMeta{
							Name: "second",
							Labels: map[string]string{
								"second": "true",
							},
						},
					},
				},
			},
		},
		{
			desc: "use duplicate match expression values in node selector",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"pool1"},
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      "kubernetes.io/hostname",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{"first", "second"},
										},
										{
											Key:      "kubernetes.io/hostname",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{"second", "first"},
										},
									},
								},
							},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
						Spec: v1beta1.L2AdvertisementSpec{
							NodeSelectors: []metav1.LabelSelector{
								{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      "kubernetes.io/hostname",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{"first"},
										},
									},
								},
							},
							IPAddressPools: []string{"pool1"},
						},
					},
				},
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "first",
							Labels: map[string]string{
								"first": "true",
							},
						},
					}, {
						ObjectMeta: metav1.ObjectMeta{
							Name: "second",
							Labels: map[string]string{
								"second": "true",
							},
						},
					},
				},
			},
		},
		{
			desc: "no nodes means all nodes",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"10.20.0.0/16",
							},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "l2adv1",
						},
					},
				},
				Nodes: []corev1.Node{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "first",
							Labels: map[string]string{
								"first": "true",
							},
						},
					}, {
						ObjectMeta: metav1.ObjectMeta{
							Name: "second",
							Labels: map[string]string{
								"second": "true",
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						CIDR:       []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
						AutoAssign: true,
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes: map[string]bool{
									"first":  true,
									"second": true,
								},
							},
						},
						L2Advertisements: []*L2Advertisement{{
							Nodes: map[string]bool{
								"first":  true,
								"second": true,
							},
							AllInterfaces: true,
						}},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "advertisement with peer selector",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "pool1",
						},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{
								"1.2.3.0/24",
							},
						},
					},
				},
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:   42,
							ASN:     42,
							Address: "1.2.3.4",
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "adv1",
						},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							LocalPref:         uint32(100),
							IPAddressPools:    []string{"pool1"},
							Peers:             []string{"peer1"},
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						ASN:           42,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								LocalPref:           100,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
								Peers:               []string{"peer1"},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "peer with dynamic asn",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							DynamicASN: v1beta2.InternalASNMode,
							Address:    "1.2.3.4",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         42,
						DynamicASN:    "internal",
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "peer without asn or dynamic asn",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							ASN:        0,
							DynamicASN: "",
						},
					},
				},
			},
		},
		{
			desc: "peer with both asn and dynamic asn",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							ASN:        42,
							DynamicASN: v1beta2.InternalASNMode,
						},
					},
				},
			},
		},
		{
			desc: "unnumbered peer without address with interface ok",
			crs: ClusterResources{

				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							DynamicASN: v1beta2.InternalASNMode,
							Interface:  "net0",
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						Iface:         "net0",
						MyASN:         42,
						DynamicASN:    "internal",
						NodeSelectors: []labels.Selector{labels.Everything()},
						EBGPMultiHop:  false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "unnumbered peer without address without interface nok",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "invalid",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:      42,
							DynamicASN: "internal",
						},
					},
				},
			},
		},
		{
			desc: "unnumbered peer with address with interface nok",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "invalid",
						},
						Spec: v1beta2.BGPPeerSpec{
							Address:    "1.2.3.4",
							Interface:  "net0",
							MyASN:      42,
							DynamicASN: "internal",
						},
					},
				},
			},
		},
		{
			desc: "peer with DisableMP field",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:     42,
							ASN:       142,
							Address:   "1.2.3.4",
							DisableMP: true, //nolint:staticcheck // kept for backwards compatibility
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:                   "peer1",
						MyASN:                  42,
						ASN:                    142,
						Addr:                   netip.MustParseAddr("1.2.3.4"),
						NodeSelectors:          []labels.Selector{labels.Everything()},
						DisableMP:              true,
						DualStackAddressFamily: false,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "peer with localASN field",
			crs: ClusterResources{
				Peers: []v1beta2.BGPPeer{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "peer1",
						},
						Spec: v1beta2.BGPPeerSpec{
							MyASN:    100,
							ASN:      200,
							Address:  "1.2.3.4",
							LocalASN: 65410,
						},
					},
				},
			},
			want: &Config{
				Peers: map[string]*Peer{
					"peer1": {
						Name:          "peer1",
						MyASN:         100,
						ASN:           200,
						Addr:          netip.MustParseAddr("1.2.3.4"),
						NodeSelectors: []labels.Selector{labels.Everything()},
						LocalASN:      65410,
					},
				},
				Pools:       &Pools{ByName: map[string]*Pool{}},
				BFDProfiles: map[string]*BFDProfile{},
			},
		},
		{
			desc: "aggregation length different panic",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "0"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"::-0.0.0.0"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							LocalPref:      4,
							IPAddressPools: []string{"0"},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv2"},
						Spec: v1beta1.BGPAdvertisementSpec{
							IPAddressPools: []string{"0"},
						},
					},
				},
			},
			want: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			got, err := For(test.crs, DontValidate, test.opts)
			if err != nil && test.want != nil {
				t.Errorf("%q: parse failed: %s", test.desc, err)
				return
			}
			if test.want == nil && err == nil {
				t.Errorf("%q: parse unexpectedly succeeded", test.desc)
				return
			}
			selectorComparer := cmp.Comparer(func(x, y labels.Selector) bool {
				if x == nil {
					return y == nil
				}
				if y == nil {
					return x == nil
				}
				// Nothing() and Everything() have the same string
				// representation, stupidly. So, compare explicitly for
				// Nothing.
				if x == labels.Nothing() {
					return y == labels.Nothing()
				}
				if y == labels.Nothing() {
					return x == labels.Nothing()
				}
				return x.String() == y.String()
			})
			// We don't care about comparing cidrPerAddress as it's calculated
			cidrPerAddressComparer := cmp.Comparer(func(x, y map[string][]netip.Prefix) bool {
				return true
			})

			if diff := cmp.Diff(test.want, got, selectorComparer, cidrPerAddressComparer, cmpopts.EquateComparable(netip.Addr{}, netip.Prefix{}), cmp.AllowUnexported(Pool{})); diff != "" {
				t.Errorf("%q: parse returned wrong result (-want, +got)\n%s", test.desc, diff)
			}
		})
	}
}

func TestBGPAdvertisementAggregationPerFamily(t *testing.T) {
	tests := []struct {
		name                string
		address             string
		aggregationLength   int32
		aggregationLengthV6 int32
		wantErr             string
	}{
		{
			name:                "broad IPv6 aggregate too wide",
			address:             "::ffff:192.0.2.0/95",
			aggregationLength:   32,
			aggregationLengthV6: 64,
			wantErr:             "invalid aggregation length 64: prefix 95",
		},
		{
			name:                "broad IPv6 aggregate matches boundary",
			address:             "::ffff:192.0.2.0/95",
			aggregationLength:   32,
			aggregationLengthV6: 95,
		},
		{
			name:                "crossing range IPv6 aggregate too wide",
			address:             "::fffe:ffff:ffff-::1:0:0:0",
			aggregationLength:   32,
			aggregationLengthV6: 127,
			wantErr:             "invalid aggregation length 127: prefix 128",
		},
		{
			name:                "crossing range host routes",
			address:             "::fffe:ffff:ffff-::1:0:0:0",
			aggregationLength:   32,
			aggregationLengthV6: 128,
		},
		{
			name:              "IPv4 range aggregation unchanged",
			address:           "3.3.3.2-3.3.3.254",
			aggregationLength: 26,
		},
		{
			name:                "IPv4 range aggregate too wide",
			address:             "3.3.3.2-3.3.3.254",
			aggregationLength:   24,
			aggregationLengthV6: 128,
			wantErr:             "invalid aggregation length 24: prefix 26",
		},
		{
			name:                "IPv6 range aggregation unchanged",
			address:             "2001:db8::2-2001:db8::fe",
			aggregationLengthV6: 122,
		},
		{
			name:                "IPv6 range aggregate too wide",
			address:             "2001:db8::2-2001:db8::fe",
			aggregationLength:   32,
			aggregationLengthV6: 120,
			wantErr:             "invalid aggregation length 120: prefix 122",
		},
		{
			name:    "IPv4 default route",
			address: "0.0.0.0/0",
		},
		{
			name:    "IPv6 default route",
			address: "::/0",
		},
		{
			name:    "zero-padded IPv6 default route",
			address: "::/000",
		},
		{
			name:                "broad IPv6 ignores IPv4 aggregation length",
			address:             "::ffff:192.0.2.0/95",
			aggregationLengthV6: 95,
		},
		{
			name:                "unmapped broad IPv6 aggregate matches boundary",
			address:             "::/80",
			aggregationLengthV6: 80,
		},
		{
			name:                "unmapped broad IPv6 aggregate too wide",
			address:             "::/80",
			aggregationLengthV6: 79,
			wantErr:             "invalid aggregation length 79: prefix 80",
		},
		{
			name:    "mapped IPv4 default route",
			address: "::ffff:0:0/96",
		},
		{
			name:              "mapped IPv4 aggregate matches boundary",
			address:           "::ffff:192.0.2.0/120",
			aggregationLength: 24,
		},
		{
			name:              "mapped IPv4 aggregate too wide",
			address:           "::ffff:192.0.2.0/120",
			aggregationLength: 23,
			wantErr:           "invalid aggregation length 23: prefix 24",
		},
		{
			name:              "zero-padded IPv4 aggregate matches boundary",
			address:           "192.0.2.0/024",
			aggregationLength: 24,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resources := ClusterResources{
				Pools: []v1beta1.IPAddressPool{{
					ObjectMeta: metav1.ObjectMeta{Name: "pool"},
					Spec: v1beta1.IPAddressPoolSpec{
						Addresses: []string{test.address},
					},
				}},
				BGPAdvs: []v1beta1.BGPAdvertisement{{
					ObjectMeta: metav1.ObjectMeta{Name: "adv"},
					Spec: v1beta1.BGPAdvertisementSpec{
						AggregationLength:   ptr.To(test.aggregationLength),
						AggregationLengthV6: ptr.To(test.aggregationLengthV6),
					},
				}},
			}
			_, err := For(resources, ValidationFor("frr"), ForOptions{})
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("For() error = %v, want error containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("For() unexpected error: %v", err)
			}
		})
	}
}

func TestBGPAdvertisementCompatibilityWithMixedFamilyPool(t *testing.T) {
	tests := []struct {
		name                string
		aggregationLength   int32
		aggregationLengthV6 int32
		wantCompatible      bool
	}{
		{
			name:                "shared IPv4 routes",
			aggregationLength:   32,
			aggregationLengthV6: 128,
		},
		{
			name:                "shared IPv6 routes",
			aggregationLength:   24,
			aggregationLengthV6: 120,
		},
		{
			name:                "disjoint route lengths",
			aggregationLength:   24,
			aggregationLengthV6: 128,
			wantCompatible:      true,
		},
	}
	for _, ipv4First := range []bool{false, true} {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/ipv4First=%t", test.name, ipv4First), func(t *testing.T) {
				// The IPv6 range must not implicitly supply IPv4 capacity. Add
				// an explicit IPv4 prefix to exercise a real dual-stack pool.
				addresses := []string{"::fffe:ffff:ff00-::1:0:0:ff", "192.0.2.0/24"}
				if ipv4First {
					addresses[0], addresses[1] = addresses[1], addresses[0]
				}
				firstCR := v1beta1.BGPAdvertisement{
					ObjectMeta: metav1.ObjectMeta{Name: "first"},
					Spec: v1beta1.BGPAdvertisementSpec{
						AggregationLength:   ptr.To(int32(32)),
						AggregationLengthV6: ptr.To(int32(120)),
						LocalPref:           100,
						AsPathPrepend:       1,
					},
				}
				secondCR := v1beta1.BGPAdvertisement{
					ObjectMeta: metav1.ObjectMeta{Name: "second"},
					Spec: v1beta1.BGPAdvertisementSpec{
						AggregationLength:   ptr.To(test.aggregationLength),
						AggregationLengthV6: ptr.To(test.aggregationLengthV6),
						LocalPref:           200,
						AsPathPrepend:       2,
					},
				}
				resources := ClusterResources{
					Pools: []v1beta1.IPAddressPool{{
						ObjectMeta: metav1.ObjectMeta{Name: "pool"},
						Spec:       v1beta1.IPAddressPoolSpec{Addresses: addresses},
					}},
					Nodes:   []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node"}}},
					BGPAdvs: []v1beta1.BGPAdvertisement{firstCR},
				}
				firstConfig, err := For(resources, ValidationFor("frr-k8s"), ForOptions{})
				if err != nil {
					t.Fatalf("first advertisement alone rejected: %v", err)
				}
				resources.BGPAdvs = []v1beta1.BGPAdvertisement{secondCR}
				secondConfig, err := For(resources, ValidationFor("frr-k8s"), ForOptions{})
				if err != nil {
					t.Fatalf("second advertisement alone rejected: %v", err)
				}
				pool := firstConfig.Pools.ByName["pool"]
				first := pool.BGPAdvertisements[0]
				second := secondConfig.Pools.ByName["pool"].BGPAdvertisements[0]
				if got := BGPAdvertisementsHaveCompatibleLocalPref(first, second, pool); got != test.wantCompatible {
					t.Errorf("local preference compatibility = %t, want %t", got, test.wantCompatible)
				}
				if got := BGPAdvertisementsHaveCompatibleAsPathPrepend(first, second, pool); got != test.wantCompatible {
					t.Errorf("AS-path compatibility = %t, want %t", got, test.wantCompatible)
				}
				for _, attribute := range []string{"local preference", "as path prepend"} {
					t.Run(attribute, func(t *testing.T) {
						candidate := *secondCR.DeepCopy()
						// Isolate each conflict so both compatibility checks
						// must be reached through the real configuration path.
						if attribute == "local preference" {
							candidate.Spec.AsPathPrepend = firstCR.Spec.AsPathPrepend
						} else {
							candidate.Spec.LocalPref = firstCR.Spec.LocalPref
						}
						resources.BGPAdvs = []v1beta1.BGPAdvertisement{firstCR, candidate}
						cfg, err := For(resources, ValidationFor("frr-k8s"), ForOptions{})
						if !test.wantCompatible {
							if err == nil || !strings.Contains(err.Error(), "invalid "+attribute) {
								t.Fatalf("For() error = %v, want %s conflict", err, attribute)
							}
							return
						}
						if err != nil {
							t.Fatalf("For() unexpected error: %v", err)
						}
						if got := len(cfg.Pools.ByName["pool"].BGPAdvertisements); got != 2 {
							t.Fatalf("attached %d advertisements, want 2", got)
						}
					})
				}
			})
		}
	}
}

func TestContainsAdvertisement(t *testing.T) {
	tests := []struct {
		desc    string
		advs    []*L2Advertisement
		toCheck *L2Advertisement
		expect  bool
	}{
		{
			desc: "Contain",
			advs: []*L2Advertisement{
				{
					Nodes: map[string]bool{
						"nodeA": true,
						"nodeB": true,
					},
					Interfaces:    []string{"eth0", "eth1"},
					AllInterfaces: false,
				},
				{
					Nodes: map[string]bool{
						"nodeB": true,
					},
					Interfaces:    []string{},
					AllInterfaces: true,
				},
			},
			toCheck: &L2Advertisement{
				Nodes: map[string]bool{
					"nodeB": true,
					"nodeA": true,
				},
				Interfaces:    []string{"eth1", "eth0"},
				AllInterfaces: false,
			},
			expect: true,
		},
		{
			desc: "Not contain: Nodes don't equal",
			advs: []*L2Advertisement{
				{
					Nodes: map[string]bool{
						"nodeA": true,
						"nodeB": true,
					},
					Interfaces:    []string{"eth0", "eth1"},
					AllInterfaces: false,
				},
			},
			toCheck: &L2Advertisement{
				Nodes: map[string]bool{
					"nodeB": true,
					"nodeC": true,
				},
				Interfaces:    []string{"eth1", "eth0"},
				AllInterfaces: false,
			},
			expect: false,
		},
		{
			desc: "Not contain: Interfaces don't equal",
			advs: []*L2Advertisement{
				{
					Nodes: map[string]bool{
						"nodeA": true,
						"nodeB": true,
					},
					Interfaces:    []string{"eth0", "eth1"},
					AllInterfaces: false,
				},
			},
			toCheck: &L2Advertisement{
				Nodes: map[string]bool{
					"nodeA": true,
					"nodeB": true,
				},
				Interfaces:    []string{"eth1"},
				AllInterfaces: false,
			},
			expect: false,
		},
		{
			desc: "Not contain: AllInterfaces doesn't equal",
			advs: []*L2Advertisement{
				{
					Nodes: map[string]bool{
						"nodeA": true,
						"nodeB": true,
					},
					Interfaces:    []string{"eth1"},
					AllInterfaces: false,
				},
			},
			toCheck: &L2Advertisement{
				Nodes: map[string]bool{
					"nodeA": true,
					"nodeB": true,
				},
				Interfaces:    []string{"eth1"},
				AllInterfaces: true,
			},
			expect: false,
		},
		{
			desc: "Same selectors should match",
			advs: []*L2Advertisement{
				{
					Nodes:            map[string]bool{"nodeA": true},
					AllInterfaces:    true,
					ServiceSelectors: []labels.Selector{selector("app=nginx")},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:            map[string]bool{"nodeA": true},
				AllInterfaces:    true,
				ServiceSelectors: []labels.Selector{selector("app=nginx")},
			},
			expect: true,
		},
		{
			desc: "Different selectors should not match",
			advs: []*L2Advertisement{
				{
					Nodes:            map[string]bool{"nodeA": true},
					AllInterfaces:    true,
					ServiceSelectors: []labels.Selector{selector("app=nginx")},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:            map[string]bool{"nodeA": true},
				AllInterfaces:    true,
				ServiceSelectors: []labels.Selector{selector("app=apache")},
			},
			expect: false,
		},
		{
			desc: "Empty vs non-empty selectors should not match",
			advs: []*L2Advertisement{
				{
					Nodes:            map[string]bool{"nodeA": true},
					AllInterfaces:    true,
					ServiceSelectors: []labels.Selector{},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:            map[string]bool{"nodeA": true},
				AllInterfaces:    true,
				ServiceSelectors: []labels.Selector{selector("app=nginx")},
			},
			expect: false,
		},
		{
			desc: "Multiple selectors in same order should match",
			advs: []*L2Advertisement{
				{
					Nodes:            map[string]bool{"nodeA": true},
					AllInterfaces:    true,
					ServiceSelectors: []labels.Selector{selector("app=apache"), selector("app=nginx")},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:            map[string]bool{"nodeA": true},
				AllInterfaces:    true,
				ServiceSelectors: []labels.Selector{selector("app=apache"), selector("app=nginx")},
			},
			expect: true,
		},
		{
			desc: "Multiple selectors in different order but with same selectors should not match",
			advs: []*L2Advertisement{
				{
					Nodes:            map[string]bool{"nodeA": true},
					AllInterfaces:    true,
					ServiceSelectors: []labels.Selector{selector("app=apache"), selector("app=nginx")},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:            map[string]bool{"nodeA": true},
				AllInterfaces:    true,
				ServiceSelectors: []labels.Selector{selector("app=nginx"), selector("app=apache")},
			},
			expect: false,
		},
		{
			desc: "Ads carrying preferences never dedupe so speaker can sum weights",
			advs: []*L2Advertisement{
				{
					Nodes:          map[string]bool{"edge-a": true},
					AllInterfaces:  true,
					PreferredNodes: map[string]int64{"edge-a": 50},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:          map[string]bool{"edge-a": true},
				AllInterfaces:  true,
				PreferredNodes: map[string]int64{"edge-a": 50},
			},
			expect: false,
		},
		{
			desc: "Existing ad has preferences but candidate does not should not dedupe",
			advs: []*L2Advertisement{
				{
					Nodes:          map[string]bool{"edge-a": true},
					AllInterfaces:  true,
					PreferredNodes: map[string]int64{"edge-a": 50},
				},
			},
			toCheck: &L2Advertisement{
				Nodes:         map[string]bool{"edge-a": true},
				AllInterfaces: true,
			},
			expect: false,
		},
		{
			desc: "Candidate has preferences but existing ad does not should not dedupe",
			advs: []*L2Advertisement{
				{
					Nodes:         map[string]bool{"edge-a": true},
					AllInterfaces: true,
				},
			},
			toCheck: &L2Advertisement{
				Nodes:          map[string]bool{"edge-a": true},
				AllInterfaces:  true,
				PreferredNodes: map[string]int64{"edge-a": 50},
			},
			expect: false,
		},
		{
			desc: "Identical ads without preferences still dedupe",
			advs: []*L2Advertisement{
				{
					Nodes:         map[string]bool{"a": true},
					AllInterfaces: true,
				},
			},
			toCheck: &L2Advertisement{
				Nodes:         map[string]bool{"a": true},
				AllInterfaces: true,
			},
			expect: true,
		},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			result := containsAdvertisement(test.advs, test.toCheck)
			if result != test.expect {
				t.Errorf("expect is %v, but result is %v", test.expect, result)
			}
		})
	}
}

func TestParseCIDRZeroPaddedPrefixLengths(t *testing.T) {
	for _, test := range []struct {
		input     string
		canonical string
	}{
		{"192.0.2.129/024", "192.0.2.129/24"},
		{"192.0.2.1/00032", "192.0.2.1/32"},
		{"192.0.2.1/000", "192.0.2.1/0"},
		{"2001:db8::1/0064", "2001:db8::1/64"},
		{"2001:db8::1/00128", "2001:db8::1/128"},
		{"::/000", "::/0"},
		{"::ffff:192.0.2.129/00120", "::ffff:192.0.2.129/120"},
		{"192.0.2.1/" + strings.Repeat("0", 100) + "24", "192.0.2.1/24"},
	} {
		t.Run(test.input, func(t *testing.T) {
			got, err := ParseCIDR(test.input)
			if err != nil {
				t.Fatalf("ParseCIDR(%q) error = %v", test.input, err)
			}
			want, err := ParseCIDR(test.canonical)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got, cmpopts.EquateComparable(netip.Prefix{})); diff != "" {
				t.Fatalf("ParseCIDR(%q) mismatch (-want +got):\n%s", test.input, diff)
			}
		})
	}
}

func TestParseCIDRRejectsMalformedPrefixLengths(t *testing.T) {
	for _, input := range []string{
		"192.0.2.0/", "192.0.2.0/+024", "192.0.2.0/-024",
		"192.0.2.0/0x18", "192.0.2.0/0_24", "192.0.2.0/0 24",
		"192.0.2.0/024 ", "192.0.2.0/024/", "192.0.2.0/033",
		"::/0129", "::/09999999999999999999999999999999",
		"192.000.2.0/024", "not-an-ip/024", "2001:db8:::1/0064",
	} {
		t.Run(input, func(t *testing.T) {
			if got, err := ParseCIDR(input); err == nil {
				t.Fatalf("ParseCIDR(%q) = %v, want error", input, got)
			}
		})
	}
}

func TestPoolsBroadIPv6CanCoexistWithIPv4(t *testing.T) {
	for _, address := range []string{
		"::/0", "::/80", "::ffff:192.0.2.0/95",
		"::fffe:ffff:ffff-::1:0:0:0",
		"::fffe:0:0-::1:0:0:0",
		"::fffe:ffff:ff00-::1:0:0:ff",
	} {
		for _, samePool := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/samePool=%t", address, samePool), func(t *testing.T) {
				resources := ClusterResources{Pools: []v1beta1.IPAddressPool{{
					ObjectMeta: metav1.ObjectMeta{Name: "ipv6"},
					Spec:       v1beta1.IPAddressPoolSpec{Addresses: []string{address}},
				}}}
				if samePool {
					resources.Pools[0].Spec.Addresses = append(resources.Pools[0].Spec.Addresses, "192.0.2.0/24")
				} else {
					resources.Pools = append(resources.Pools, v1beta1.IPAddressPool{
						ObjectMeta: metav1.ObjectMeta{Name: "ipv4"},
						Spec:       v1beta1.IPAddressPoolSpec{Addresses: []string{"192.0.2.0/24"}},
					})
				}
				if _, err := For(resources, ValidationFor("frr"), ForOptions{}); err != nil {
					t.Fatalf("independent IPv4 and IPv6 pools rejected: %v", err)
				}
			})
		}
	}
}

func TestParseCIDRIPv4MappedPrefixes(t *testing.T) {
	tests := []struct {
		name string
		cidr string
		want []netip.Prefix
	}{
		{
			name: "mapped prefix converts to IPv4",
			cidr: "::ffff:192.0.2.0/120",
			want: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		},
		{
			name: "mapped prefix with host bits converts to IPv4",
			cidr: "::ffff:192.0.2.129/120",
			want: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		},
		{
			name: "mapped prefix at /96 converts to IPv4 default route",
			cidr: "::ffff:0:0/96",
			want: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
		},
		{
			name: "prefix shorter than /96 excludes mapped IPv4",
			cidr: "::ffff:192.0.2.0/95",
			want: []netip.Prefix{
				netip.MustParsePrefix("::fffe:0:0/96"),
			},
		},
		{
			name: "IPv6 range crossing the mapped block",
			cidr: "::fffe:ffff:ffff-::1:0:0:0",
			want: []netip.Prefix{
				netip.MustParsePrefix("::fffe:ffff:ffff/128"),
				netip.MustParsePrefix("::1:0:0:0/128"),
			},
		},
		{
			name: "mapped range converts to IPv4",
			cidr: "::ffff:192.0.2.0-::ffff:192.0.2.1",
			want: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/31")},
		},
		{
			name: "mixed plain and mapped IPv4 endpoints",
			cidr: "192.0.2.0-::ffff:192.0.2.1",
			want: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/31")},
		},
		{
			name: "IPv6 prefix outside the mapped block is unchanged",
			cidr: "2001:db8::/64",
			want: []netip.Prefix{netip.MustParsePrefix("2001:db8::/64")},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ParseCIDR(test.cidr)
			if err != nil {
				t.Fatalf("ParseCIDR(%q) error = %v", test.cidr, err)
			}
			if diff := cmp.Diff(test.want, got, cmpopts.EquateComparable(netip.Prefix{})); diff != "" {
				t.Fatalf("ParseCIDR(%q) mismatch (-want +got):\n%s", test.cidr, diff)
			}
		})
	}
}

func TestParseCIDRDoesNotRetainMappedIPv6(t *testing.T) {
	mapped := netip.MustParsePrefix("::ffff:0:0/96")
	for bits := 0; bits <= 128; bits++ {
		original := netip.PrefixFrom(netip.MustParseAddr("::ffff:192.0.2.129"), bits)
		t.Run(original.String(), func(t *testing.T) {
			prefixes, err := ParseCIDR(original.String())
			if err != nil {
				t.Fatal(err)
			}
			var reconstructed netipx.IPSetBuilder
			for _, prefix := range prefixes {
				if prefix.Overlaps(mapped) {
					t.Fatalf("retained IPv6 prefix %v can allocate mapped IPv4 addresses", prefix)
				}
				// Only prefixes wholly inside the mapped block represent IPv4.
				if prefix.Addr().Is4() {
					if bits < 96 {
						t.Fatalf("broad IPv6 prefix gained IPv4 prefix %v", prefix)
					}
					prefix = netip.PrefixFrom(netip.AddrFrom16(prefix.Addr().As16()), prefix.Bits()+96)
				}
				reconstructed.AddPrefix(prefix)
			}
			set, err := reconstructed.IPSet()
			if err != nil {
				t.Fatal(err)
			}
			var expected netipx.IPSetBuilder
			expected.AddPrefix(original.Masked())
			if bits < 96 {
				// Broad IPv6 inputs retain all non-mapped IPv6 addresses,
				// but must not turn the mapped block into IPv4 capacity.
				expected.RemovePrefix(mapped)
			}
			want, err := expected.IPSet()
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want.Prefixes(), set.Prefixes(), cmpopts.EquateComparable(netip.Prefix{})); diff != "" {
				t.Fatalf("address coverage changed (-want +got):\n%s", diff)
			}
		})
	}
}

func TestParseCIDRIPv6RangeCoverage(t *testing.T) {
	mapped := netip.MustParsePrefix("::ffff:0:0/96")
	for _, address := range []string{
		"::fffe:ffff:ffff-::1:0:0:0",
		"::fffe:0:0-::1:0:0:0",
		"::fffe:ffff:ff00-::1:0:0:ff",
		"::-::1:ffff:ffff:ffff",
		"2001:db8::2-2001:db8::fe",
	} {
		t.Run(address, func(t *testing.T) {
			configured, err := parseConfiguredPrefixes(address)
			if err != nil {
				t.Fatal(err)
			}
			for _, prefix := range configured {
				if ipfamily.ForCIDR(prefix) != ipfamily.IPv6 {
					t.Fatalf("native IPv6 range gained IPv4 BGP metadata %v", prefix)
				}
			}
			prefixes, err := ParseCIDR(address)
			if err != nil {
				t.Fatal(err)
			}
			var reconstructed netipx.IPSetBuilder
			for _, prefix := range prefixes {
				if !prefix.Addr().Is6() || prefix.Overlaps(mapped) {
					t.Fatalf("native IPv6 range gained IPv4 or mapped allocation prefix %v", prefix)
				}
				reconstructed.AddPrefix(prefix)
			}
			got, err := reconstructed.IPSet()
			if err != nil {
				t.Fatal(err)
			}
			start, end, _ := strings.Cut(address, "-")
			var expected netipx.IPSetBuilder
			expected.AddRange(netipx.IPRangeFrom(netip.MustParseAddr(start), netip.MustParseAddr(end)))
			expected.RemovePrefix(mapped)
			want, err := expected.IPSet()
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want.Prefixes(), got.Prefixes(), cmpopts.EquateComparable(netip.Prefix{})); diff != "" {
				t.Fatalf("IPv6 range coverage changed (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPoolsRejectMappedIPv4Overlap(t *testing.T) {
	for _, address := range []string{
		"::ffff:0.0.0.1/128",
		"::ffff:0.0.0.0/96",
		"::ffff:0.0.0.0-::ffff:0.0.0.1",
	} {
		for _, samePool := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/samePool=%t", address, samePool), func(t *testing.T) {
				resources := ClusterResources{Pools: []v1beta1.IPAddressPool{{
					ObjectMeta: metav1.ObjectMeta{Name: "first"},
					Spec: v1beta1.IPAddressPoolSpec{
						Addresses:     []string{address},
						AvoidBuggyIPs: true,
					},
				}}}
				if samePool {
					resources.Pools[0].Spec.Addresses = append(resources.Pools[0].Spec.Addresses, "0.0.0.1/32")
				} else {
					resources.Pools = append(resources.Pools, v1beta1.IPAddressPool{
						ObjectMeta: metav1.ObjectMeta{Name: "second"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"0.0.0.1/32"},
						},
					})
				}
				cfg, err := For(resources, DontValidate, ForOptions{})
				if err == nil || !strings.Contains(err.Error(), "overlaps") {
					t.Fatalf("For() error = %v, want overlapping pool error", err)
				}
				if cfg != nil {
					t.Fatal("For() returned a config with overlapping addresses")
				}
			})
		}
	}
}

func FuzzParseCIDR(f *testing.F) {
	f.Fuzz(func(t *testing.T, input string) {
		_, _ = ParseCIDR(input)
	})
}

func TestServiceSelectors(t *testing.T) {
	tests := []struct {
		desc    string
		crs     ClusterResources
		want    *Config
		wantErr string
	}{
		{
			desc: "BGP advertisement with service selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
								ServiceSelectors:    []labels.Selector{selector("app=nginx")},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "L2 advertisement with service selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24"},
						},
					},
				},
				L2Advs: []v1beta1.L2Advertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.L2AdvertisementSpec{
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "web"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						L2Advertisements: []*L2Advertisement{
							{
								Nodes:            map[string]bool{},
								AllInterfaces:    true,
								ServiceSelectors: []labels.Selector{selector("app=web")},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "BGP advertisement with multiple service selectors (OR logic)",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
								{
									MatchLabels: map[string]string{"app": "apache"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
								ServiceSelectors:    []labels.Selector{selector("app=apache"), selector("app=nginx")}, // sorted
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "BGP advertisement - serviceSelectors with non-default aggregationLength is mutually exclusive",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](24),
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			wantErr: "serviceSelectors and aggregationLength are mutually exclusive",
		},
		{
			desc: "BGP advertisement - serviceSelectors with non-default aggregationLengthV6 is mutually exclusive",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"2001:db8::/64"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLengthV6: ptr.To[int32](64),
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			wantErr: "serviceSelectors and aggregationLengthV6 are mutually exclusive",
		},
		{
			desc: "BGP advertisement - serviceSelectors with default aggregationLengthV4 is allowed",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength: ptr.To[int32](32),
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
								ServiceSelectors:    []labels.Selector{selector("app=nginx")},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "BGP advertisement - serviceSelectors with default aggregationLengthV6 is allowed",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1000::/64"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLengthV6: ptr.To[int32](128),
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1000::/64")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
								ServiceSelectors:    []labels.Selector{selector("app=nginx")},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "BGP advertisement - serviceSelectors with both default aggregationLength and aggregationLengthV6 is allowed",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24", "1000::/64"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							AggregationLength:   ptr.To[int32](32),
							AggregationLengthV6: ptr.To[int32](128),
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			want: &Config{
				Pools: &Pools{ByName: map[string]*Pool{
					"pool1": {
						Name:       "pool1",
						AutoAssign: true,
						CIDR:       []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24"), netip.MustParsePrefix("1000::/64")},
						BGPAdvertisements: []*BGPAdvertisement{
							{
								Name:                "adv1",
								AggregationLength:   32,
								AggregationLengthV6: 128,
								Communities:         map[community.BGPCommunity]bool{},
								Nodes:               map[string]bool{},
								ServiceSelectors:    []labels.Selector{selector("app=nginx")},
							},
						},
					},
				}},
				BFDProfiles: map[string]*BFDProfile{},
				Peers:       map[string]*Peer{},
			},
		},
		{
			desc: "duplicate service selectors",
			crs: ClusterResources{
				Pools: []v1beta1.IPAddressPool{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "pool1"},
						Spec: v1beta1.IPAddressPoolSpec{
							Addresses: []string{"1.2.3.0/24"},
						},
					},
				},
				BGPAdvs: []v1beta1.BGPAdvertisement{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "adv1"},
						Spec: v1beta1.BGPAdvertisementSpec{
							ServiceSelectors: []metav1.LabelSelector{
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
								{
									MatchLabels: map[string]string{"app": "nginx"},
								},
							},
						},
					},
				},
			},
			wantErr: "duplicate definition of serviceSelectors",
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			got, err := For(tt.crs, DontValidate, ForOptions{})
			if tt.wantErr != "" {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.wantErr)
					return
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			selectorComparer := cmp.Comparer(func(x, y labels.Selector) bool {
				if x == nil && y == nil {
					return true
				}
				if x == nil || y == nil {
					return false
				}
				return x.String() == y.String()
			})
			cidrPerAddressComparer := cmp.Comparer(func(x, y map[string][]netip.Prefix) bool {
				return true
			})

			if diff := cmp.Diff(tt.want, got, selectorComparer, cidrPerAddressComparer, cmpopts.EquateComparable(netip.Addr{}, netip.Prefix{}), cmp.AllowUnexported(Pool{})); diff != "" {
				t.Errorf("parse returned wrong result (-want, +got)\n%s", diff)
			}
		})
	}
}

func TestL2AdvertisementFromCRPreferred(t *testing.T) {
	edgeNodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "edge-a", Labels: map[string]string{"role": "edge", "zone": "primary"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "edge-b", Labels: map[string]string{"role": "edge"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Labels: map[string]string{"role": "worker"}}},
	}

	tests := []struct {
		desc             string
		nodes            []corev1.Node
		crd              v1beta1.L2Advertisement
		wantNodes        map[string]bool
		wantPreferred    map[string]int64
		wantSvcSelectors []string
	}{
		{
			desc:  "preferred selector scores matching nodes",
			nodes: edgeNodes,
			crd: v1beta1.L2Advertisement{
				ObjectMeta: metav1.ObjectMeta{Name: "prefer-edge"},
				Spec: v1beta1.L2AdvertisementSpec{
					PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
						{Weight: 100, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
					},
				},
			},
			wantNodes:     map[string]bool{"edge-a": true, "edge-b": true, "worker-a": true},
			wantPreferred: map[string]int64{"edge-a": 100, "edge-b": 100},
		},
		{
			desc:  "service selectors do not restrict preferred scoring",
			nodes: edgeNodes,
			crd: v1beta1.L2Advertisement{
				ObjectMeta: metav1.ObjectMeta{Name: "prefer-edge-with-svc-selectors"},
				Spec: v1beta1.L2AdvertisementSpec{
					ServiceSelectors: []metav1.LabelSelector{
						{MatchLabels: map[string]string{"app": "web"}},
					},
					PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
						{Weight: 100, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
					},
				},
			},
			wantNodes:        map[string]bool{"edge-a": true, "edge-b": true, "worker-a": true},
			wantPreferred:    map[string]int64{"edge-a": 100, "edge-b": 100},
			wantSvcSelectors: []string{"app=web"},
		},
		{
			desc:  "no preferred selectors leaves PreferredNodes nil",
			nodes: edgeNodes,
			crd: v1beta1.L2Advertisement{
				ObjectMeta: metav1.ObjectMeta{Name: "basic"},
				Spec:       v1beta1.L2AdvertisementSpec{},
			},
			wantNodes:     map[string]bool{"edge-a": true, "edge-b": true, "worker-a": true},
			wantPreferred: nil,
		},
		{
			desc:  "preferred selectors disjoint from node selectors yield no scores",
			nodes: edgeNodes,
			crd: v1beta1.L2Advertisement{
				ObjectMeta: metav1.ObjectMeta{Name: "disjoint"},
				Spec: v1beta1.L2AdvertisementSpec{
					NodeSelectors: []metav1.LabelSelector{
						{MatchLabels: map[string]string{"role": "worker"}},
					},
					PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
						{Weight: 50, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
					},
				},
			},
			wantNodes:     map[string]bool{"worker-a": true},
			wantPreferred: nil,
		},
		{
			desc:  "multiple preferred selectors sum on matching nodes",
			nodes: edgeNodes,
			crd: v1beta1.L2Advertisement{
				ObjectMeta: metav1.ObjectMeta{Name: "sum-edge-zone"},
				Spec: v1beta1.L2AdvertisementSpec{
					PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
						{Weight: 40, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
						{Weight: 30, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"zone": "primary"}}},
					},
				},
			},
			wantNodes:     map[string]bool{"edge-a": true, "edge-b": true, "worker-a": true},
			wantPreferred: map[string]int64{"edge-a": 70, "edge-b": 40},
		},
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := l2AdvertisementFromCR(tc.crd, tc.nodes)
			if err != nil {
				t.Fatalf("l2AdvertisementFromCR returned error: %v", err)
			}
			if tc.wantNodes != nil {
				if diff := cmp.Diff(tc.wantNodes, got.Nodes); diff != "" {
					t.Fatalf("Nodes mismatch (-want +got):\n%s", diff)
				}
			}
			if diff := cmp.Diff(tc.wantPreferred, got.PreferredNodes); diff != "" {
				t.Fatalf("PreferredNodes mismatch (-want +got):\n%s", diff)
			}
			gotSvcSelectors := make([]string, 0, len(got.ServiceSelectors))
			for _, s := range got.ServiceSelectors {
				gotSvcSelectors = append(gotSvcSelectors, s.String())
			}
			if diff := cmp.Diff(tc.wantSvcSelectors, gotSvcSelectors, cmp.Transformer("nilEmpty", func(in []string) []string {
				if len(in) == 0 {
					return nil
				}
				return in
			})); diff != "" {
				t.Fatalf("ServiceSelectors mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetL2AdvertisementsToPoolsPreferred(t *testing.T) {
	tests := []struct {
		desc          string
		pools         []v1beta1.IPAddressPool
		advs          []v1beta1.L2Advertisement
		wantPreferred []map[string]int64
	}{
		{
			desc: "pool selected by name and selector attaches once",
			pools: []v1beta1.IPAddressPool{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Labels: map[string]string{"shared": "true"}},
					Spec:       v1beta1.IPAddressPoolSpec{Addresses: []string{"10.20.0.0/24"}},
				},
			},
			advs: []v1beta1.L2Advertisement{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "prefer-edge"},
					Spec: v1beta1.L2AdvertisementSpec{
						IPAddressPools: []string{"pool-a"},
						IPAddressPoolSelectors: []metav1.LabelSelector{
							{MatchLabels: map[string]string{"shared": "true"}},
						},
						PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
							{Weight: 50, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
						},
					},
				},
			},
			wantPreferred: []map[string]int64{{"edge-a": 50}},
		},
		{
			desc: "two CRs targeting the same pool attach independently",
			pools: []v1beta1.IPAddressPool{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
					Spec:       v1beta1.IPAddressPoolSpec{Addresses: []string{"10.20.0.0/24"}},
				},
			},
			advs: []v1beta1.L2Advertisement{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "ad1-edge-70"},
					Spec: v1beta1.L2AdvertisementSpec{
						IPAddressPools: []string{"pool-a"},
						PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
							{Weight: 70, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "ad2-edge-30"},
					Spec: v1beta1.L2AdvertisementSpec{
						IPAddressPools: []string{"pool-a"},
						PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
							{Weight: 30, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
						},
					},
				},
			},
			wantPreferred: []map[string]int64{{"edge-a": 30}, {"edge-a": 70}},
		},
		{
			desc: "one CR with two selectors sums on the same node",
			pools: []v1beta1.IPAddressPool{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
					Spec:       v1beta1.IPAddressPoolSpec{Addresses: []string{"10.20.0.0/24"}},
				},
			},
			advs: []v1beta1.L2Advertisement{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "sum-edge-zone"},
					Spec: v1beta1.L2AdvertisementSpec{
						IPAddressPools: []string{"pool-a"},
						PreferredNodeSelectors: []v1beta1.PreferredNodeSelector{
							{Weight: 40, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}},
							{Weight: 30, Preference: metav1.LabelSelector{MatchLabels: map[string]string{"zone": "primary"}}},
						},
					},
				},
			},
			wantPreferred: []map[string]int64{{"edge-a": 70}},
		},
	}

	nodes := []corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "edge-a", Labels: map[string]string{"role": "edge", "zone": "primary"}}},
	}

	sortPreferred := func(s []map[string]int64) {
		sort.Slice(s, func(i, j int) bool {
			var ti, tj int64
			for _, v := range s[i] {
				ti += v
			}
			for _, v := range s[j] {
				tj += v
			}
			return ti < tj
		})
	}

	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			poolMap := map[string]*Pool{"pool-a": {Name: "pool-a"}}
			if err := setL2AdvertisementsToPools(tc.pools, tc.advs, nodes, poolMap); err != nil {
				t.Fatalf("setL2AdvertisementsToPools: %v", err)
			}
			gotAds := poolMap["pool-a"].L2Advertisements
			gotPreferred := make([]map[string]int64, 0, len(gotAds))
			for _, a := range gotAds {
				gotPreferred = append(gotPreferred, a.PreferredNodes)
			}
			sortPreferred(gotPreferred)
			sortPreferred(tc.wantPreferred)
			if diff := cmp.Diff(tc.wantPreferred, gotPreferred); diff != "" {
				t.Fatalf("pool-a L2Advertisements mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPeerFromCRNormalizesAddresses(t *testing.T) {
	tests := []struct {
		name, address, source, iface string
		wantAddress, wantSource      netip.Addr
	}{
		{
			name:    "IPv4-mapped peer and source",
			address: "::ffff:192.0.2.1", source: "::ffff:192.0.2.2",
			wantAddress: netip.MustParseAddr("192.0.2.1"), wantSource: netip.MustParseAddr("192.0.2.2"),
		},
		{
			name: "IPv4 peer with no source", address: "192.0.2.1",
			wantAddress: netip.MustParseAddr("192.0.2.1"),
		},
		{
			name:    "IPv6 peer and source remain IPv6",
			address: "2001:db8::1", source: "2001:db8::2",
			wantAddress: netip.MustParseAddr("2001:db8::1"), wantSource: netip.MustParseAddr("2001:db8::2"),
		},
		{name: "unnumbered peer remains unset", iface: "eth0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer, err := peerFromCR(v1beta2.BGPPeer{Spec: v1beta2.BGPPeerSpec{
				MyASN: 64512, ASN: 64513, Address: tt.address, SrcAddress: tt.source, Interface: tt.iface,
			}}, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if peer.Addr != tt.wantAddress || peer.SrcAddr != tt.wantSource {
				t.Fatalf("peer/source = (%s, %s), want (%s, %s)", peer.Addr, peer.SrcAddr, tt.wantAddress, tt.wantSource)
			}
		})
	}
}

func TestPeerFromCRRejectsZones(t *testing.T) {
	for _, field := range []string{"peer", "source", "routerID"} {
		t.Run(field, func(t *testing.T) {
			spec := v1beta2.BGPPeerSpec{MyASN: 64512, ASN: 64513, Address: "2001:db8::1"}
			switch field {
			case "peer":
				spec.Address = "2001:db8::1%eth0"
			case "source":
				spec.SrcAddress = "2001:db8::2%eth0"
			case "routerID":
				spec.RouterID = "2001:db8::3%eth0"
			}
			if _, err := peerFromCR(v1beta2.BGPPeer{Spec: spec}, nil, false); err == nil {
				t.Fatal("accepted a scoped BGP address")
			}
		})
	}
}

func TestParseCIDRRejectsZones(t *testing.T) {
	for _, input := range []string{
		"2001:db8::1%eth0-2001:db8::2",
		"2001:db8::1-2001:db8::2%eth0",
		"2001:db8::1%eth0-2001:db8::2%eth0",
		"2001:db8::1%eth0-2001:db8::2%eth1",
	} {
		t.Run(input, func(t *testing.T) {
			if got, err := ParseCIDR(input); err == nil {
				t.Fatalf("accepted scoped range as %v", got)
			}
		})
	}
}
