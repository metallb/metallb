// Copyright 2017 Google Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config // import "go.universe.tf/metallb/internal/config"

import (
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"errors"

	metallbv1beta1 "go.universe.tf/metallb/api/v1beta1"
	metallbv1beta2 "go.universe.tf/metallb/api/v1beta2"
	"go.universe.tf/metallb/internal/bgp/community"
	"go.universe.tf/metallb/internal/ipfamily"
	"go4.org/netipx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
)

type ClusterResources struct {
	Pools           []metallbv1beta1.IPAddressPool    `json:"ipaddresspools"`
	Peers           []metallbv1beta2.BGPPeer          `json:"bgppeers"`
	BFDProfiles     []metallbv1beta1.BFDProfile       `json:"bfdprofiles"`
	BGPAdvs         []metallbv1beta1.BGPAdvertisement `json:"bgpadvertisements"`
	L2Advs          []metallbv1beta1.L2Advertisement  `json:"l2advertisements"`
	Communities     []metallbv1beta1.Community        `json:"communities"`
	PasswordSecrets map[string]corev1.Secret          `json:"passwordsecrets"`
	Nodes           []corev1.Node                     `json:"nodes"`
	Namespaces      []corev1.Namespace                `json:"namespaces"`
	BGPExtras       corev1.ConfigMap                  `json:"bgpextras"`
}

// ForOptions holds optional parameters for the For config parser.
type ForOptions struct {
	// FRRK8sSecretPassthrough skips resolving password secrets locally and passes
	// the secret reference as-is to frr-k8s. Used when frr-k8s runs in a separate
	// namespace and the secret is created there directly.
	FRRK8sSecretPassthrough bool
}

// Config is a parsed MetalLB configuration.
type Config struct {
	// Routers that MetalLB should peer with.
	Peers map[string]*Peer
	// Address pools from which to allocate load balancer IPs.
	Pools *Pools
	// BFD profiles that can be used by peers.
	BFDProfiles map[string]*BFDProfile
	// Protocol dependent extra config. Currently used only by FRR
	BGPExtras string
}

// Pools contains address pools and its namespace/service specific allocations.
type Pools struct {
	// ByName a map containing all configured pools.
	ByName map[string]*Pool
	// ByNamespace contains pool names pinned to specific namespace.
	ByNamespace map[string][]string
	// ByServiceSelector contains pool names which has service selection labels.
	ByServiceSelector []string
}

// Proto holds the protocol we are speaking.
type Proto string

// MetalLB supported protocols.
const (
	BGP    Proto = "bgp"
	Layer2 Proto = "layer2"
)

const bgpExtrasField = "extras"

var Protocols = []Proto{
	BGP, Layer2,
}

// Peer is the configuration of a BGP peering session.
type Peer struct {
	// Peer name.
	Name string
	// AS number to use for the local end of the session.
	MyASN uint32
	// AS number to expect from the remote end of the session.
	ASN uint32
	// Detect the AS number to use for the remote end of the session.
	DynamicASN string
	// Address to dial when establishing the session.
	Addr netip.Addr
	// Iface is the Interface to use for Unnumbered BGP peering.
	// When Iface is set, the Addr field must be unconfigured (netip.Addr{}).
	Iface string
	// Source address to use when establishing the session.
	SrcAddr netip.Addr
	// Port to dial when establishing the session.
	Port uint16
	// Requested BGP hold time, per RFC4271.
	HoldTime *time.Duration
	// Requested BGP keepalive time, per RFC4271.
	KeepaliveTime *time.Duration
	// Requested BGP connect time, controls how long BGP waits between connection attempts to a neighbor.
	ConnectTime *time.Duration
	// BGP router ID to advertise to the peer
	RouterID netip.Addr
	// Only connect to this peer on nodes that match one of these
	// selectors.
	NodeSelectors []labels.Selector
	// Authentication password for routers enforcing TCP MD5 authenticated sessions
	Password string
	// The password set in the secret referenced by the secret reference, in clear text
	SecretPassword string
	// Optional reference to the secret that holds the password.
	PasswordRef corev1.SecretReference
	// The optional BFD profile to be used for this BGP session
	BFDProfile string
	// Optional EnableGracefulRestart enable BGP graceful restart functionality at the peer level.
	EnableGracefulRestart bool
	// Optional ebgp peer is multi-hops away.
	EBGPMultiHop bool
	// Optional name of the vrf to establish the session from
	VRF string
	// Option to advertise v4 addresses over v6 sessions and viceversa.
	DualStackAddressFamily bool
	// Deprecated: DisableMP is deprecated in favor of dualStackAddressFamily.
	DisableMP bool
	// LocalASN, if non-zero, will be advertised to the peer using
	// "neighbor <peer> local-as <ASN> no-prepend replace-as".
	// Supported for FRR mode only.
	LocalASN uint32
}

// Pool is the configuration of an IP address pool.
type Pool struct {
	// Pool Name
	Name string
	// The addresses that are part of this pool, expressed as CIDR
	// prefixes. config.Parse guarantees that these are
	// non-overlapping, both within and between pools.
	CIDR []netip.Prefix
	// Some buggy consumer devices mistakenly drop IPv4 traffic for IP
	// addresses ending in .0 or .255, due to poor implementations of
	// smurf protection. This setting marks such addresses as
	// unusable, for maximum compatibility with ancient parts of the
	// internet.
	AvoidBuggyIPs bool
	// If false, prevents IP addresses to be automatically assigned
	// from this pool.
	AutoAssign bool

	// The list of BGPAdvertisements associated with this address pool.
	BGPAdvertisements []*BGPAdvertisement

	// The list of L2Advertisements associated with this address pool.
	L2Advertisements []*L2Advertisement

	// Configured prefix boundaries for BGP validation, before broad IPv6
	// prefixes are split around the mapped block for allocation in CIDR.
	cidrsPerAddresses map[string][]netip.Prefix

	ServiceAllocations *ServiceAllocation
}

// ServiceAllocation makes ip pool allocation to specific namespace and/or service.
type ServiceAllocation struct {
	// The priority of ip pool for a given service allocation.
	Priority int
	// Set of namespaces on which ip pool can be attached.
	Namespaces sets.Set[string]
	// Service selectors to select service for which ip pool can be used
	// for ip allocation.
	ServiceSelectors []labels.Selector
}

// BGPAdvertisement describes one translation from an IP address to a BGP advertisement.
type BGPAdvertisement struct {
	// The name of the advertisement
	Name string
	// Roll up the IP address into a CIDR prefix of this
	// length. Optional, defaults to 32 (i.e. no aggregation) if not
	// specified.
	AggregationLength int
	// Optional, defaults to 128 (i.e. no aggregation) if not
	// specified.
	AggregationLengthV6 int
	// Value of the LOCAL_PREF BGP path attribute. Used only when
	// advertising to IBGP peers (i.e. Peer.MyASN == Peer.ASN).
	LocalPref uint32
	// Specifies the number of times to prepend the ASN to the AS-path
	// on outgoing BGP updates, artificially lengthening the path for traffic
	// engineering. Optional, defaults to 0 (no prepending).
	AsPathPrepend uint8
	// Value of the COMMUNITIES path attribute.
	Communities map[community.BGPCommunity]bool
	// The map of nodes allowed for this advertisement
	Nodes map[string]bool
	// Used to declare the intent of announcing IPs
	// only to the BGPPeers in this list.
	Peers []string
	// Sorted list of service selectors to select services for which advertisement is applied.
	ServiceSelectors []labels.Selector
}

type L2Advertisement struct {
	// The map of nodes allowed for this advertisement
	Nodes map[string]bool
	// The interfaces in Nodes allowed for this advertisement
	Interfaces []string
	// AllInterfaces tells if all the interfaces are allowed for this advertisement
	AllInterfaces bool
	// Sorted list of service selectors to select services for which advertisement is applied.
	ServiceSelectors []labels.Selector
	// PreferredNodes maps an eligible node (subset of Nodes) to its aggregated
	// preference weight for this advertisement. Missing keys score zero.
	PreferredNodes map[string]int64
}

// BFDProfile describes a BFD profile to be applied to a set of peers.
type BFDProfile struct {
	Name             string
	ReceiveInterval  *uint32
	TransmitInterval *uint32
	DetectMultiplier *uint32
	EchoInterval     *uint32
	EchoMode         bool
	PassiveMode      bool
	MinimumTTL       *uint32
}

func (p *Pools) IsEmpty(pool string) bool {
	return p.ByName[pool] == nil
}

// Parse loads and validates a Config from bs.
func For(resources ClusterResources, validate Validate, opts ForOptions) (*Config, error) {
	err := validate(resources)
	if err != nil {
		return nil, err
	}

	cfg := &Config{}

	cfg.BFDProfiles, err = bfdProfilesFor(resources)
	if err != nil {
		return nil, err
	}

	cfg.Peers, err = peersFor(resources, cfg.BFDProfiles, opts)
	if err != nil {
		return nil, err
	}

	cfg.Pools, err = poolsFor(resources)
	if err != nil {
		return nil, err
	}

	cfg.BGPExtras = bgpExtrasFor(resources)

	err = validateConfig(cfg)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

func bfdProfilesFor(resources ClusterResources) (map[string]*BFDProfile, error) {
	res := make(map[string]*BFDProfile)
	for i, bfd := range resources.BFDProfiles {
		parsed, err := bfdProfileFromCR(bfd)
		if err != nil {
			return nil, fmt.Errorf("parsing bfd profile #%d: %s", i+1, err)
		}
		if _, ok := res[parsed.Name]; ok {
			return nil, fmt.Errorf("found duplicate bfd profile name %s", parsed.Name)
		}
		res[bfd.Name] = parsed
	}
	return res, nil
}

func peersFor(resources ClusterResources, BFDProfiles map[string]*BFDProfile, opts ForOptions) (map[string]*Peer, error) {
	var res = make(map[string]*Peer)
	for _, p := range resources.Peers {
		peer, err := peerFromCR(p, resources.PasswordSecrets, opts.FRRK8sSecretPassthrough)
		if err != nil {
			return nil, fmt.Errorf("parsing peer %s %w", p.Name, err)
		}
		if peer.BFDProfile != "" {
			if _, ok := BFDProfiles[peer.BFDProfile]; !ok {
				return nil, TransientError{fmt.Sprintf("peer %s referencing non existing bfd profile %s", p.Name, peer.BFDProfile)}
			}
		}
		for _, ep := range res {
			// TODO: Be smarter regarding conflicting peers. For example, two
			// peers could have a different hold time but they'd still result
			// in two BGP sessions between the speaker and the remote host.
			if reflect.DeepEqual(peer, ep) {
				return nil, fmt.Errorf("peer %s already exists", p.Name)
			}
		}
		res[peer.Name] = peer
	}
	return res, nil
}

func poolsFor(resources ClusterResources) (*Pools, error) {
	pools := make(map[string]*Pool)
	communities, err := communitiesFromCrs(resources.Communities)
	if err != nil {
		return nil, err
	}

	var allCIDRs []netip.Prefix
	for _, p := range resources.Pools {
		pool, err := addressPoolFromCR(p, resources.Namespaces)
		if err != nil {
			return nil, fmt.Errorf("parsing address pool %s: %s", p.Name, err)
		}

		// Check that the pool isn't already defined
		if pools[p.Name] != nil {
			return nil, fmt.Errorf("duplicate definition of pool %q", p.Name)
		}

		// Check that all specified CIDR ranges are non-overlapping.
		for _, cidr := range pool.CIDR {
			for _, m := range allCIDRs {
				if cidr.Overlaps(m) {
					return nil, fmt.Errorf("CIDR %q in pool %q overlaps with already defined CIDR %q", cidr, p.Name, m)
				}
			}
			allCIDRs = append(allCIDRs, cidr)
		}

		pools[p.Name] = pool
	}

	err = setL2AdvertisementsToPools(resources.Pools, resources.L2Advs, resources.Nodes, pools)
	if err != nil {
		return nil, err
	}

	err = validateDuplicateBGPAdvertisements(resources.BGPAdvs)
	if err != nil {
		return nil, err
	}

	err = setBGPAdvertisementsToPools(resources.Pools, resources.BGPAdvs, resources.Nodes, pools, communities)
	if err != nil {
		return nil, err
	}

	return &Pools{ByName: pools, ByNamespace: poolsByNamespace(pools),
		ByServiceSelector: poolsByServiceSelector(pools)}, nil
}

func bgpExtrasFor(resources ClusterResources) string {
	if resources.BGPExtras.Data == nil {
		return ""
	}
	return resources.BGPExtras.Data[bgpExtrasField]
}

func communitiesFromCrs(cs []metallbv1beta1.Community) (map[string]community.BGPCommunity, error) {
	communities := map[string]community.BGPCommunity{}
	for _, c := range cs {
		for _, communityAlias := range c.Spec.Communities {
			v, err := community.New(communityAlias.Value)
			if err != nil {
				return nil, fmt.Errorf("parsing community %q: %s", communityAlias.Name, err)
			}
			if _, ok := communities[communityAlias.Name]; ok {
				return nil, fmt.Errorf("duplicate definition of community %q", communityAlias.Name)
			}
			communities[communityAlias.Name] = v
		}
	}
	return communities, nil
}

func peerFromCR(p metallbv1beta2.BGPPeer, passwordSecrets map[string]corev1.Secret, frrk8sSecretPassthrough bool) (*Peer, error) {
	if p.Spec.MyASN == 0 {
		return nil, errors.New("missing local ASN")
	}
	if p.Spec.ASN == 0 && p.Spec.DynamicASN == "" {
		return nil, errors.New("missing peer ASN and dynamicASN")
	}
	if p.Spec.ASN != 0 && p.Spec.DynamicASN != "" {
		return nil, errors.New("both peer ASN and dynamicASN specified")
	}
	if p.Spec.DynamicASN != "" && p.Spec.DynamicASN != metallbv1beta2.InternalASNMode && p.Spec.DynamicASN != metallbv1beta2.ExternalASNMode {
		return nil, fmt.Errorf("invalid dynamicASN %s", p.Spec.DynamicASN)
	}
	if p.Spec.ASN == p.Spec.MyASN && p.Spec.EBGPMultiHop {
		return nil, errors.New("invalid ebgp-multihop parameter set for an ibgp peer")
	}
	if p.Spec.Address == "" && p.Spec.Interface == "" {
		return nil, fmt.Errorf("peer has no Address or Interface specified")
	}

	if p.Spec.Address != "" && p.Spec.Interface != "" {
		return nil, fmt.Errorf("peer has both Address and Interface specified")
	}

	if strings.ContainsAny(p.Spec.Interface, "\n\r") {
		return nil, fmt.Errorf("interface for peer %q/%q contains invalid characters", p.Namespace, p.Name)
	}

	holdTime, keepaliveTime, err := parseTimers(p.Spec.HoldTime, p.Spec.KeepaliveTime)
	if err != nil {
		return nil, fmt.Errorf("invalid BGPPeer timers: %w", err)
	}

	var ip netip.Addr
	if p.Spec.Address != "" {
		ip, err = netip.ParseAddr(p.Spec.Address)
		if err != nil || ip.Zone() != "" {
			return nil, fmt.Errorf("invalid BGPPeer address %q", p.Spec.Address)
		}
		ip = ip.Unmap()
	}

	// Ideally we would set a default RouterID here, instead of having
	// to do it elsewhere in the code. Unfortunately, we don't know
	// the node IP here.
	var routerID netip.Addr
	if p.Spec.RouterID != "" {
		routerID, err = netip.ParseAddr(p.Spec.RouterID)
		if err != nil || routerID.Zone() != "" {
			return nil, fmt.Errorf("invalid router ID %q", p.Spec.RouterID)
		}
		routerID = routerID.Unmap()
	}
	var src netip.Addr
	src, err = netip.ParseAddr(p.Spec.SrcAddress)
	if p.Spec.SrcAddress != "" && (err != nil || src.Zone() != "") {
		return nil, fmt.Errorf("invalid source IP %q", p.Spec.SrcAddress)
	}
	src = src.Unmap()

	err = validateLabelSelectorDuplicate(p.Spec.NodeSelectors, "nodeSelectors")
	if err != nil {
		return nil, err
	}

	var nodeSels []labels.Selector
	for _, s := range p.Spec.NodeSelectors {
		labelSelector, err := metav1.LabelSelectorAsSelector(&s)
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("failed to convert peer %s node selector", p.Name))
		}
		nodeSels = append(nodeSels, labelSelector)
	}
	if len(nodeSels) == 0 {
		nodeSels = []labels.Selector{labels.Everything()}
	}

	if p.Spec.Password != "" && p.Spec.PasswordSecret.Name != "" {
		return nil, fmt.Errorf("can not have both password and secret ref set in peer config %q/%q", p.Namespace, p.Name)
	}

	if strings.ContainsAny(p.Spec.Password, "\n\r") {
		return nil, fmt.Errorf("password for peer %q/%q contains invalid characters", p.Namespace, p.Name)
	}

	secretPassword := ""
	if p.Spec.PasswordSecret.Name != "" && !frrk8sSecretPassthrough {
		secretPassword, err = passwordFromSecretForPeer(p, passwordSecrets)
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("failed to parse peer %s password secret", p.Name))
		}
		if strings.ContainsAny(secretPassword, "\n\r") {
			return nil, fmt.Errorf("password secret for peer %q/%q contains invalid characters", p.Namespace, p.Name)
		}
	}

	if strings.ContainsAny(p.Spec.VRFName, "\n\r") {
		return nil, fmt.Errorf("VRF name for peer %q/%q contains invalid characters", p.Namespace, p.Name)
	}

	var connectTime *time.Duration
	if p.Spec.ConnectTime != nil {
		connectTime = ptr.To(p.Spec.ConnectTime.Duration)
	}

	return &Peer{
		Name:                   p.Name,
		MyASN:                  p.Spec.MyASN,
		ASN:                    p.Spec.ASN,
		DynamicASN:             string(p.Spec.DynamicASN),
		Addr:                   ip,
		Iface:                  p.Spec.Interface,
		SrcAddr:                src,
		Port:                   p.Spec.Port,
		HoldTime:               holdTime,
		KeepaliveTime:          keepaliveTime,
		ConnectTime:            connectTime,
		RouterID:               routerID,
		NodeSelectors:          nodeSels,
		SecretPassword:         secretPassword,
		Password:               p.Spec.Password,
		PasswordRef:            p.Spec.PasswordSecret,
		BFDProfile:             p.Spec.BFDProfile,
		EnableGracefulRestart:  p.Spec.EnableGracefulRestart,
		EBGPMultiHop:           p.Spec.EBGPMultiHop,
		VRF:                    p.Spec.VRFName,
		DualStackAddressFamily: p.Spec.DualStackAddressFamily,
		DisableMP:              p.Spec.DisableMP, //nolint:staticcheck // SA1019: intentionally using deprecated field for translation
		LocalASN:               p.Spec.LocalASN,
	}, nil
}

func passwordFromSecretForPeer(p metallbv1beta2.BGPPeer, passwordSecrets map[string]corev1.Secret) (string, error) {
	secret, ok := passwordSecrets[p.Spec.PasswordSecret.Name]
	if !ok {
		return "", TransientError{Message: fmt.Sprintf("secret ref not found for peer config %q/%q", p.Namespace, p.Name)}
	}

	if secret.Type != corev1.SecretTypeBasicAuth {
		return "", fmt.Errorf("secret type mismatch on %q/%q, type %q is expected ", secret.Namespace,
			secret.Name, corev1.SecretTypeBasicAuth)
	}

	srcPass, ok := secret.Data["password"]
	if !ok {
		return "", fmt.Errorf("password not specified in the secret %q/%q", secret.Namespace, secret.Name)
	}

	return string(srcPass), nil
}

func addressPoolFromCR(p metallbv1beta1.IPAddressPool, namespaces []corev1.Namespace) (*Pool, error) {
	if p.Name == "" {
		return nil, errors.New("missing pool name")
	}

	ret := &Pool{
		Name:          p.Name,
		AvoidBuggyIPs: p.Spec.AvoidBuggyIPs,
		AutoAssign:    true,
	}

	if p.Spec.AutoAssign != nil {
		ret.AutoAssign = *p.Spec.AutoAssign
	}

	if len(p.Spec.Addresses) == 0 {
		return nil, errors.New("pool has no prefixes defined")
	}

	ret.cidrsPerAddresses = map[string][]netip.Prefix{}
	for _, cidr := range p.Spec.Addresses {
		nets, err := parseConfiguredPrefixes(cidr)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q in pool %q: %s", cidr, p.Name, err)
		}
		ret.CIDR = append(ret.CIDR, normalizeIPPrefixes(nets)...)
		ret.cidrsPerAddresses[cidr] = nets
	}

	serviceAllocations, err := addressPoolServiceAllocationsFromCR(p, namespaces)
	if err != nil {
		return nil, err
	}
	ret.ServiceAllocations = serviceAllocations

	return ret, nil
}

func addressPoolServiceAllocationsFromCR(p metallbv1beta1.IPAddressPool, namespaces []corev1.Namespace) (*ServiceAllocation, error) {
	if p.Spec.AllocateTo == nil {
		return nil, nil
	}
	poolNamespaces := sets.Set[string]{}
	for _, poolNs := range p.Spec.AllocateTo.Namespaces {
		if poolNamespaces.Has(poolNs) {
			return nil, errors.New("duplicate definition in namespaces field")
		}
		poolNamespaces.Insert(poolNs)
	}
	serviceAllocations := &ServiceAllocation{Priority: p.Spec.AllocateTo.Priority, Namespaces: poolNamespaces}
	if len(poolNamespaces) == 0 && len(p.Spec.AllocateTo.NamespaceSelectors) == 0 && len(p.Spec.AllocateTo.ServiceSelectors) == 0 {
		// If no specific namespaces or service selectors are set, match everything
		serviceAllocations.ServiceSelectors = []labels.Selector{labels.Everything()}
		return serviceAllocations, nil
	}
	err := validateLabelSelectorDuplicate(p.Spec.AllocateTo.NamespaceSelectors, "namespaceSelectors")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(p.Spec.AllocateTo.ServiceSelectors, "serviceSelectors")
	if err != nil {
		return nil, err
	}
	for i := range p.Spec.AllocateTo.NamespaceSelectors {
		l, err := metav1.LabelSelectorAsSelector(&p.Spec.AllocateTo.NamespaceSelectors[i])
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("invalid namespace label selector %v in ip pool %s", &p.Spec.AllocateTo.NamespaceSelectors[i], p.Name))
		}
		for _, ns := range namespaces {
			nsLabels := labels.Set(ns.Labels)
			if l.Matches(nsLabels) {
				serviceAllocations.Namespaces.Insert(ns.Name)
			}
		}
	}
	for i := range p.Spec.AllocateTo.ServiceSelectors {
		l, err := metav1.LabelSelectorAsSelector(&p.Spec.AllocateTo.ServiceSelectors[i])
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("invalid service label selector %v in ip pool %s", p.Spec.AllocateTo.ServiceSelectors[i], p.Name))
		}
		serviceAllocations.ServiceSelectors = append(serviceAllocations.ServiceSelectors, l)
	}
	return serviceAllocations, nil
}

func poolsByNamespace(pools map[string]*Pool) map[string][]string {
	var poolsForNamespace map[string][]string
	for _, pool := range pools {
		if pool.ServiceAllocations == nil {
			continue
		}
		if poolsForNamespace == nil && len(pool.ServiceAllocations.Namespaces) > 0 {
			poolsForNamespace = make(map[string][]string)
		}
		for namespace := range pool.ServiceAllocations.Namespaces {
			poolsForNamespace[namespace] = append(poolsForNamespace[namespace], pool.Name)
		}
	}
	return poolsForNamespace
}

func poolsByServiceSelector(pools map[string]*Pool) []string {
	var poolsByServiceSelector []string
	for _, pool := range pools {
		if pool.ServiceAllocations == nil || len(pool.ServiceAllocations.ServiceSelectors) == 0 {
			continue
		}
		poolsByServiceSelector = append(poolsByServiceSelector, pool.Name)
	}
	sort.Strings(poolsByServiceSelector)
	return poolsByServiceSelector
}

func bfdProfileFromCR(p metallbv1beta1.BFDProfile) (*BFDProfile, error) {
	if p.Name == "" {
		return nil, fmt.Errorf("missing bfd profile name")
	}
	res := &BFDProfile{}
	res.Name = p.Name
	var err error
	res.DetectMultiplier, err = bfdIntFromConfig(p.Spec.DetectMultiplier, 2, 255)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("invalid detect multiplier value"))
	}
	res.ReceiveInterval, err = bfdIntFromConfig(p.Spec.ReceiveInterval, 10, 60000)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("invalid receive interval value"))
	}
	res.TransmitInterval, err = bfdIntFromConfig(p.Spec.TransmitInterval, 10, 60000)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("invalid transmit interval value"))
	}
	res.MinimumTTL, err = bfdIntFromConfig(p.Spec.MinimumTTL, 1, 254)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("invalid minimum ttl value"))
	}
	res.EchoInterval, err = bfdIntFromConfig(p.Spec.EchoInterval, 10, 60000)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("invalid echo interval value"))
	}
	if p.Spec.EchoMode != nil {
		res.EchoMode = *p.Spec.EchoMode
	}
	if p.Spec.PassiveMode != nil {
		res.PassiveMode = *p.Spec.PassiveMode
	}

	return res, nil
}

// setL2AdvertisementsToPools populates the L2Advertisements field of each pool
// in ipPoolMap. It converts each L2Advertisement CR into an internal representation
// (resolving node selectors) and assigns it to every matching pool.
// The function is called for its side effects: the goal is to modify ipPoolMap in place.
func setL2AdvertisementsToPools(ipPools []metallbv1beta1.IPAddressPool, l2Advs []metallbv1beta1.L2Advertisement,
	nodes []corev1.Node, ipPoolMap map[string]*Pool) error {
	for _, l2Adv := range l2Advs {
		adv, err := l2AdvertisementFromCR(l2Adv, nodes)
		if err != nil {
			return err
		}
		ipPoolsSelected, err := filterPoolsWithLabelSelector(ipPools, l2Adv.Spec.IPAddressPoolSelectors)
		if err != nil {
			return err
		}
		// No pool selector means select all pools
		if len(l2Adv.Spec.IPAddressPools) == 0 && len(l2Adv.Spec.IPAddressPoolSelectors) == 0 {
			for _, pool := range ipPoolMap {
				if !containsAdvertisement(pool.L2Advertisements, adv) {
					pool.L2Advertisements = append(pool.L2Advertisements, adv)
				}
			}
			continue
		}
		// The same CR can reach a pool through both ipAddressPools and a
		// matching ipAddressPoolSelectors entry. Attach once so the speaker
		// doesn't sum the ad's preference weights twice.
		allPools := sets.New(l2Adv.Spec.IPAddressPools...).Insert(ipPoolsSelected.UnsortedList()...)
		for poolName := range allPools {
			if pool, ok := ipPoolMap[poolName]; ok {
				if !containsAdvertisement(pool.L2Advertisements, adv) {
					pool.L2Advertisements = append(pool.L2Advertisements, adv)
				}
			}
		}
	}
	return nil
}

// setBGPAdvertisementsToPools populates the BGPAdvertisements field of each pool
// in ipPoolMap. It converts each BGPAdvertisement CR into an internal representation
// (resolving node selectors) and assigns it to every matching pool.
// The function is called for its side effects: the goal is to modify ipPoolMap in place.
func setBGPAdvertisementsToPools(ipPools []metallbv1beta1.IPAddressPool, bgpAdvs []metallbv1beta1.BGPAdvertisement,
	nodes []corev1.Node, ipPoolMap map[string]*Pool, communities map[string]community.BGPCommunity) error {
	for _, bgpAdv := range bgpAdvs {
		adv, err := bgpAdvertisementFromCR(bgpAdv, communities, nodes)
		if err != nil {
			return err
		}
		ipPoolsSelected, err := filterPoolsWithLabelSelector(ipPools, bgpAdv.Spec.IPAddressPoolSelectors)
		if err != nil {
			return err
		}
		// No pool selector means select all pools
		if len(bgpAdv.Spec.IPAddressPools) == 0 && len(bgpAdv.Spec.IPAddressPoolSelectors) == 0 {
			for _, pool := range ipPoolMap {
				err := validateBGPAdvPerPool(adv, pool)
				if err != nil {
					return err
				}
				pool.BGPAdvertisements = append(pool.BGPAdvertisements, adv)
			}
			continue
		}
		for _, poolName := range append(bgpAdv.Spec.IPAddressPools, ipPoolsSelected.UnsortedList()...) {
			if pool, ok := ipPoolMap[poolName]; ok {
				err := validateBGPAdvPerPool(adv, pool)
				if err != nil {
					return err
				}
				pool.BGPAdvertisements = append(pool.BGPAdvertisements, adv)
			}
		}
	}
	return nil
}

func l2AdvertisementFromCR(crdAd metallbv1beta1.L2Advertisement, nodes []corev1.Node) (*L2Advertisement, error) {
	err := validateDuplicate(crdAd.Spec.IPAddressPools, "ipAddressPools")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(crdAd.Spec.IPAddressPoolSelectors, "ipAddressPoolSelectors")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(crdAd.Spec.NodeSelectors, "nodeSelectors")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(crdAd.Spec.ServiceSelectors, "serviceSelectors")
	if err != nil {
		return nil, err
	}
	selected, err := selectedNodes(nodes, crdAd.Spec.NodeSelectors)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("failed to parse node selector for %s", crdAd.Name))
	}
	serviceSelectors, err := parseSelectors(crdAd.Spec.ServiceSelectors)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("failed to parse service selector for %s", crdAd.Name))
	}
	preferredNodes, err := preferredNodeScores(nodes, selected, crdAd.Spec.PreferredNodeSelectors)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("failed to parse preferred node selectors for %s", crdAd.Name))
	}
	l2 := &L2Advertisement{
		Nodes:            selected,
		Interfaces:       crdAd.Spec.Interfaces,
		ServiceSelectors: serviceSelectors,
		PreferredNodes:   preferredNodes,
	}
	if len(crdAd.Spec.Interfaces) == 0 {
		l2.AllInterfaces = true
	}
	return l2, nil
}

func preferredNodeScores(nodes []corev1.Node, eligible map[string]bool, preferred []metallbv1beta1.PreferredNodeSelector) (map[string]int64, error) {
	if len(preferred) == 0 {
		return nil, nil
	}
	selectors := make([]labels.Selector, 0, len(preferred))
	weights := make([]int64, 0, len(preferred))
	for i := range preferred {
		sel, err := metav1.LabelSelectorAsSelector(&preferred[i].Preference)
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("invalid preferred node selector %v", preferred[i].Preference))
		}
		selectors = append(selectors, sel)
		weights = append(weights, int64(preferred[i].Weight))
	}

	scores := make(map[string]int64)
	for _, node := range nodes {
		if !eligible[node.Name] {
			continue
		}
		nodeLabels := labels.Set(node.Labels)
		var total int64
		for i, sel := range selectors {
			if sel.Matches(nodeLabels) {
				total += weights[i]
			}
		}
		if total > 0 {
			scores[node.Name] = total
		}
	}
	if len(scores) == 0 {
		return nil, nil
	}
	return scores, nil
}

func bgpAdvertisementFromCR(crdAd metallbv1beta1.BGPAdvertisement, communities map[string]community.BGPCommunity, nodes []corev1.Node) (*BGPAdvertisement, error) {
	err := validateDuplicate(crdAd.Spec.IPAddressPools, "ipAddressPools")
	if err != nil {
		return nil, err
	}
	err = validateDuplicate(crdAd.Spec.Communities, "community")
	if err != nil {
		return nil, err
	}
	err = validateDuplicate(crdAd.Spec.Peers, "peers")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(crdAd.Spec.IPAddressPoolSelectors, "ipAddressPoolSelectors")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(crdAd.Spec.NodeSelectors, "nodeSelectors")
	if err != nil {
		return nil, err
	}
	err = validateLabelSelectorDuplicate(crdAd.Spec.ServiceSelectors, "serviceSelectors")
	if err != nil {
		return nil, err
	}

	if len(crdAd.Spec.ServiceSelectors) > 0 {
		if crdAd.Spec.AggregationLength != nil && *crdAd.Spec.AggregationLength != 32 {
			return nil, fmt.Errorf("serviceSelectors and aggregationLength are mutually exclusive, both cannot be set in %s", crdAd.Name)
		}
		if crdAd.Spec.AggregationLengthV6 != nil && *crdAd.Spec.AggregationLengthV6 != 128 {
			return nil, fmt.Errorf("serviceSelectors and aggregationLengthV6 are mutually exclusive, both cannot be set in %s", crdAd.Name)
		}
	}

	ad := &BGPAdvertisement{
		Name:                crdAd.Name,
		AggregationLength:   32,
		AggregationLengthV6: 128,
		LocalPref:           0,
		Communities:         map[community.BGPCommunity]bool{},
		AsPathPrepend:       0,
	}

	if crdAd.Spec.AggregationLength != nil {
		ad.AggregationLength = int(*crdAd.Spec.AggregationLength) // TODO CRD cast
	}
	if ad.AggregationLength > 32 {
		return nil, fmt.Errorf("invalid aggregation length %d for IPv4", ad.AggregationLength)
	}
	if crdAd.Spec.AggregationLengthV6 != nil {
		ad.AggregationLengthV6 = int(*crdAd.Spec.AggregationLengthV6) // TODO CRD cast
		if ad.AggregationLengthV6 > 128 {
			return nil, fmt.Errorf("invalid aggregation length %d for IPv6", ad.AggregationLengthV6)
		}
	}

	ad.LocalPref = crdAd.Spec.LocalPref
	ad.AsPathPrepend = crdAd.Spec.AsPathPrepend

	if len(crdAd.Spec.Peers) > 0 {
		ad.Peers = make([]string, 0, len(crdAd.Spec.Peers))
		ad.Peers = append(ad.Peers, crdAd.Spec.Peers...)
	}

	for _, c := range crdAd.Spec.Communities {
		v, err := getCommunityValue(c, communities)
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("invalid community %q in BGP advertisement", c))
		}
		ad.Communities[v] = true
	}

	selected, err := selectedNodes(nodes, crdAd.Spec.NodeSelectors)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("failed to parse node selector for %s", crdAd.Name))
	}
	ad.Nodes = selected

	serviceSelectors, err := parseSelectors(crdAd.Spec.ServiceSelectors)
	if err != nil {
		return nil, errors.Join(err, fmt.Errorf("failed to parse service selector for %s", crdAd.Name))
	}
	ad.ServiceSelectors = serviceSelectors

	return ad, nil
}

// getCommunityValue returns the BGPCommunity from the communities map if it exists there. Otherwise, it creates a
// new BGP community object from the provided communityString.
func getCommunityValue(communityString string, communities map[string]community.BGPCommunity) (community.BGPCommunity, error) {
	if v, ok := communities[communityString]; ok {
		return v, nil
	}

	var c community.BGPCommunity
	c, err := community.New(communityString)
	if errors.Is(err, community.ErrInvalidCommunityValue) {
		return c, err
	}
	// Return TransientError on invalidCommunityFormat, in case it refers
	// a Community resource that doesn't exist yet.
	if errors.Is(err, community.ErrInvalidCommunityFormat) {
		return c, TransientError{err.Error()}
	}
	return c, nil
}

func parseTimers(ht, ka *metav1.Duration) (*time.Duration, *time.Duration, error) {
	if ht == nil && ka == nil {
		return nil, nil, nil
	}

	var holdTime *time.Duration
	var keepaliveTime *time.Duration
	if ht != nil && ka != nil {
		holdTime = &ht.Duration
		keepaliveTime = &ka.Duration
	}
	if ht != nil && ka == nil {
		holdTime = &ht.Duration
		keepaliveTime = ptr.To(ht.Duration / 3)
	}
	if ht == nil && ka != nil {
		holdTime = ptr.To(ka.Duration * 3)
		keepaliveTime = &ka.Duration
	}

	rounded := time.Duration(int(holdTime.Seconds())) * time.Second
	if rounded != 0 && rounded < 3*time.Second {
		return nil, nil, fmt.Errorf("invalid hold time %q: must be 0 or >=3s", ht)
	}

	if *keepaliveTime > *holdTime {
		return nil, nil, fmt.Errorf("invalid keepaliveTime %q, must be lower than holdTime %q", ka, ht)
	}

	return holdTime, keepaliveTime, nil
}

func validateBGPAdvPerPool(adv *BGPAdvertisement, pool *Pool) error {
	for addr, cidrs := range pool.cidrsPerAddresses {
		// Use configured boundaries rather than allocation prefixes, which may
		// have been split to exclude mapped addresses. For ranges, retain the
		// least-specific-prefix check within each family.
		for _, family := range []ipfamily.Family{ipfamily.IPv4, ipfamily.IPv6} {
			lowest := lowestMask(cidrs, family)
			if lowest < 0 {
				continue
			}
			maxLength := adv.AggregationLength
			if family == ipfamily.IPv6 {
				maxLength = adv.AggregationLengthV6
			}
			if maxLength < lowest {
				return fmt.Errorf("invalid aggregation length %d: prefix %d in "+
					"this pool is more specific than the aggregation length for addresses %s", maxLength, lowest, addr)
			}
		}
	}

	// Do not verify that BGP ADVs set a unique local preference and as path prepend values when service selectors are used,
	// because in that case we don't know which services will be advertised via this advertisement.
	if len(adv.ServiceSelectors) > 0 {
		return nil
	}
	for _, bgpAdv := range pool.BGPAdvertisements {
		if len(bgpAdv.ServiceSelectors) > 0 {
			continue
		}
		if !BGPAdvertisementsHaveCompatibleLocalPref(adv, bgpAdv, pool) {
			return fmt.Errorf("invalid local preference %d: local preferernce %d was "+
				"already set for the same type of BGP update. Check existing BGP advertisements "+
				"with common pools and aggregation lengths", adv.LocalPref, bgpAdv.LocalPref)
		}
		if !BGPAdvertisementsHaveCompatibleAsPathPrepend(adv, bgpAdv, pool) {
			return fmt.Errorf("invalid as path prepend %d: as path prepend %d was "+
				"already set for the same type of BGP update. Check existing BGP advertisements "+
				"with common pools and aggregation lengths", adv.AsPathPrepend, bgpAdv.AsPathPrepend)
		}
	}

	return nil
}

// BGPAdvertisementsHaveCompatibleLocalPref checks if two BGP advertisements have compatible local preferences,
// assuming both target at least one shared service.
func BGPAdvertisementsHaveCompatibleLocalPref(newAdv, adv *BGPAdvertisement, pool *Pool) bool {
	return newAdv.LocalPref == adv.LocalPref || !bgpAdvertisementsOverlap(newAdv, adv, pool)
}

// BGPAdvertisementsHaveCompatibleAsPathPrepend checks if two BGP advertisements have compatible as path prepend,
// assuming both target at least one shared service.
func BGPAdvertisementsHaveCompatibleAsPathPrepend(newAdv, adv *BGPAdvertisement, pool *Pool) bool {
	return newAdv.AsPathPrepend == adv.AsPathPrepend || !bgpAdvertisementsOverlap(newAdv, adv, pool)
}

// bgpAdvertisementsOverlap reports whether two advertisements can produce the
// same BGP update (same prefix length, shared peer, and shared node).
func bgpAdvertisementsOverlap(newAdv, adv *BGPAdvertisement, pool *Pool) bool {
	// BGP ADVs with different aggregation length don't overlap
	if isAggrLengthDifferent(newAdv, adv, pool) {
		return false
	}
	// BGP ADVs with strictly disjoint sets of BGP peers don't overlap
	if !haveSharedPeers(newAdv, adv) {
		return false
	}
	// BGP ADVs with the same aggregation length and shared BGP peers
	// overlap if they are announced from shared nodes.
	return haveSharedNodes(newAdv, adv)
}

func haveSharedPeers(newAdv, adv *BGPAdvertisement) bool {
	if len(newAdv.Peers) == 0 || len(adv.Peers) == 0 {
		// An empty Peers list means "all peers". If either advertisement applies to all peers,
		// their peer targets implicitly overlap.
		return true
	}
	for _, peer := range newAdv.Peers {
		if slices.Contains(adv.Peers, peer) {
			return true
		}
	}
	return false
}

func haveSharedNodes(newAdv, adv *BGPAdvertisement) bool {
	for node := range newAdv.Nodes {
		if adv.Nodes[node] {
			return true
		}
	}
	return false
}

func isAggrLengthDifferent(newAdv, adv *BGPAdvertisement, pool *Pool) bool {
	var hasV4, hasV6 bool
	for _, cidrs := range pool.cidrsPerAddresses {
		for _, cidr := range cidrs {
			family := ipfamily.ForCIDR(cidr)
			if family == ipfamily.IPv4 {
				hasV4 = true
			}
			if family == ipfamily.IPv6 {
				hasV6 = true
			}
			if hasV4 && hasV6 {
				break
			}
		}
		if hasV4 && hasV6 {
			break
		}
	}

	if !hasV6 && !hasV4 { // compatible?!
		return true
	}
	if adv.AggregationLength != newAdv.AggregationLength && !hasV6 {
		return true
	}
	if adv.AggregationLengthV6 != newAdv.AggregationLengthV6 && !hasV4 {
		return true
	}
	// has both, both must be different
	if adv.AggregationLength != newAdv.AggregationLength && adv.AggregationLengthV6 != newAdv.AggregationLengthV6 {
		return true
	}
	return false
}

// ParseCIDR returns normalized prefixes suitable for address allocation.
func ParseCIDR(cidr string) ([]netip.Prefix, error) {
	prefixes, err := parseConfiguredPrefixes(cidr)
	if err != nil {
		return nil, err
	}
	return normalizeIPPrefixes(prefixes), nil
}

// parseConfiguredPrefixes preserves configured prefix boundaries for BGP validation.
func parseConfiguredPrefixes(cidr string) ([]netip.Prefix, error) {
	if !strings.Contains(cidr, "-") {
		canonical := cidr
		// net.ParseCIDR accepted zero-padded decimal prefix lengths. Keep
		// that compatibility while leaving all other validation to netip.
		if address, bits, ok := strings.Cut(cidr, "/"); ok {
			if length, err := strconv.ParseUint(bits, 10, 8); err == nil {
				canonical = address + "/" + strconv.FormatUint(length, 10)
			}
		}
		n, err := netip.ParsePrefix(canonical)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q", cidr)
		}
		return []netip.Prefix{n.Masked()}, nil
	}

	fs := strings.SplitN(cidr, "-", 2)
	if len(fs) != 2 {
		return nil, fmt.Errorf("invalid IP range %q", cidr)
	}
	start, err := netip.ParseAddr(strings.TrimSpace(fs[0]))
	if err != nil || start.Zone() != "" {
		return nil, fmt.Errorf("invalid IP range %q: invalid start IP %q", cidr, fs[0])
	}
	end, err := netip.ParseAddr(strings.TrimSpace(fs[1]))
	if err != nil || end.Zone() != "" {
		return nil, fmt.Errorf("invalid IP range %q: invalid end IP %q", cidr, fs[1])
	}
	start = start.Unmap()
	end = end.Unmap()

	if ipfamily.ForAddress(start) != ipfamily.ForAddress(end) {
		return nil, fmt.Errorf("invalid IP range %q: start and end IPs must be the same family", cidr)
	}

	if start.Compare(end) > 0 {
		return nil, fmt.Errorf("invalid IP range %q: start IP %q is after the end IP %q", cidr, start, end)
	}

	prefixes := netipx.IPRangeFrom(start, end).Prefixes()
	if start.Is6() {
		// Both endpoints are native IPv6 after Unmap. A mapped block produced
		// by range summarization must not add IPv4 capacity or BGP metadata.
		prefixes = slices.DeleteFunc(prefixes, func(prefix netip.Prefix) bool {
			return prefix.Addr().Is4In6() && prefix.Bits() >= 96
		})
	}
	return prefixes, nil
}

// normalizeIPPrefixes unmaps prefixes wholly inside the mapped IPv4 block so
// overlap checks and allocation cannot treat them as distinct addresses. Exclude
// that block from broader IPv6 prefixes without introducing IPv4 capacity.
func normalizeIPPrefixes(prefixes []netip.Prefix) []netip.Prefix {
	mapped := netip.MustParsePrefix("::ffff:0:0/96")
	mappedLast := netipx.PrefixLastIP(mapped)
	var normalized []netip.Prefix
	for _, prefix := range prefixes {
		switch {
		case prefix.Addr().Is4In6() && prefix.Bits() >= 96:
			normalized = append(normalized, netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96))
		case prefix.Overlaps(mapped):
			normalized = netipx.IPRangeFrom(prefix.Addr(), mapped.Addr().Prev()).AppendPrefixes(normalized)
			if last := netipx.PrefixLastIP(prefix); last.Compare(mappedLast) > 0 {
				normalized = netipx.IPRangeFrom(mappedLast.Next(), last).AppendPrefixes(normalized)
			}
		default:
			normalized = append(normalized, prefix)
		}
	}
	return normalized
}

// lowestMask returns -1 when no prefix belongs to the requested family.
func lowestMask(cidrs []netip.Prefix, family ipfamily.Family) int {
	lowest := -1
	for _, c := range cidrs {
		if ipfamily.ForCIDR(c) != family {
			continue
		}
		bits := c.Bits()
		if c.Addr().Is4In6() && bits >= 96 {
			// Configured mapped prefixes use IPv6 lengths for IPv4 addresses.
			bits -= 96
		}
		if lowest < 0 || bits < lowest {
			lowest = bits
		}
	}
	return lowest
}

func bfdIntFromConfig(value *uint32, min, max uint32) (*uint32, error) {
	if value == nil {
		return nil, nil
	}
	if *value < min || *value > max {
		return nil, fmt.Errorf("invalid value %d, must be in %d-%d range", *value, min, max)
	}
	return value, nil
}

func validateDuplicateBGPAdvertisements(ads []metallbv1beta1.BGPAdvertisement) error {
	for i := 0; i < len(ads); i++ {
		for j := i + 1; j < len(ads); j++ {
			if reflect.DeepEqual(ads[i], ads[j]) {
				return fmt.Errorf("duplicate definition of bgpadvertisements. advertisement %d and %d are equal", i+1, j+1)
			}
		}
	}
	return nil
}

func containsAdvertisement(advs []*L2Advertisement, toCheck *L2Advertisement) bool {
	// Preference-bearing ads must stack rather than dedupe: the speaker sums
	// PreferredNodes across every matching ad to pick the elected node.
	if len(toCheck.PreferredNodes) > 0 {
		return false
	}
	for _, adv := range advs {
		if len(adv.PreferredNodes) > 0 {
			continue
		}
		if adv.AllInterfaces != toCheck.AllInterfaces {
			continue
		}
		if !reflect.DeepEqual(adv.Nodes, toCheck.Nodes) {
			continue
		}
		if !sets.New(adv.Interfaces...).Equal(sets.New(toCheck.Interfaces...)) {
			continue
		}
		if !equality.Semantic.DeepEqual(adv.ServiceSelectors, toCheck.ServiceSelectors) {
			continue
		}
		return true
	}
	return false
}

func parseSelectors(selectors []metav1.LabelSelector) ([]labels.Selector, error) {
	if len(selectors) == 0 {
		return nil, nil
	}
	result := make([]labels.Selector, 0, len(selectors))
	for i := range selectors {
		sel, err := metav1.LabelSelectorAsSelector(&selectors[i])
		if err != nil {
			return nil, fmt.Errorf("invalid service selector %v: %w", selectors[i], err)
		}
		result = append(result, sel)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].String() < result[j].String()
	})
	return result, nil
}

// selectedNodes returns a Set of node names that match any of the provided label selectors, or if no selectors are
// specified extracts and return all node names.
func selectedNodes(nodes []corev1.Node, selectors []metav1.LabelSelector) (Set, error) {
	if len(selectors) == 0 {
		return extractNodeNames(nodes), nil
	}
	return FilterNodesWithLabelSelector(nodes, selectors)
}

func validateLabelSelectorDuplicate(labelSelectors []metav1.LabelSelector, labelSelectorType string) error {
	for _, ls := range labelSelectors {
		for _, me := range ls.MatchExpressions {
			sort.Strings(me.Values)
		}
	}
	for i := 0; i < len(labelSelectors); i++ {
		err := validateLabelSelectorMatchExpressions(labelSelectors[i].MatchExpressions)
		if err != nil {
			return err
		}
		for j := i + 1; j < len(labelSelectors); j++ {
			if labelSelectors[i].String() == labelSelectors[j].String() {
				return fmt.Errorf("duplicate definition of %s %q", labelSelectorType, labelSelectors[i])
			}
		}
	}
	return nil
}

func validateLabelSelectorMatchExpressions(matchExpressions []metav1.LabelSelectorRequirement) error {
	for i := 0; i < len(matchExpressions); i++ {
		err := validateDuplicate(matchExpressions[i].Values, "match expression value in label selector")
		if err != nil {
			return err
		}
		for j := i + 1; j < len(matchExpressions); j++ {
			if matchExpressions[i].String() == matchExpressions[j].String() {
				return fmt.Errorf("duplicate definition of %s %q", "match expressions", matchExpressions[i])
			}
		}
	}
	return nil
}

func validateDuplicate(strSlice []string, sliceType string) error {
	for i := 0; i < len(strSlice); i++ {
		for j := i + 1; j < len(strSlice); j++ {
			if strSlice[i] == strSlice[j] {
				return fmt.Errorf("duplicate definition of %s %q", sliceType, strSlice[i])
			}
		}
	}
	return nil
}

// Set represents a set. It's similar to k8s Set but uses map[string]bool as its backing store for compatibility with
// L2Advertisement's and BGPAdvertisement's `Nodes map[string]bool` field.
type Set map[string]bool

// UnsortedList returns an unsorted list from the set.
func (s Set) UnsortedList() []string {
	list := make([]string, 0, len(s))
	for item := range s {
		list = append(list, item)
	}
	return list
}

// FilterNodesWithLabelSelector returns a Set of nodes that match any of the provided label selectors.
func FilterNodesWithLabelSelector(nodes []corev1.Node, selectors []metav1.LabelSelector) (Set, error) {
	return filterWithLabelSelector(
		nodes,
		selectors,
		func(p corev1.Node) map[string]string { return p.Labels },
		func(p corev1.Node) string { return p.Name },
	)
}

// filterPoolsWithLabelSelector returns a Set of IPAddressPools that match any of the provided label selectors.
func filterPoolsWithLabelSelector(ipPools []metallbv1beta1.IPAddressPool, selectors []metav1.LabelSelector) (Set, error) {
	return filterWithLabelSelector(
		ipPools,
		selectors,
		func(p metallbv1beta1.IPAddressPool) map[string]string { return p.Labels },
		func(p metallbv1beta1.IPAddressPool) string { return p.Name },
	)
}

// filterWithLabelSelector implements the business logic for the more specific filter functions such as
// FilterNodesWithLabelSelector.
func filterWithLabelSelector[T any](toFilterSlice []T, selectors []metav1.LabelSelector,
	getLabels func(T) map[string]string, getName func(T) string) (Set, error) {
	labelSelectors := []labels.Selector{}
	for _, selector := range selectors {
		l, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			return nil, errors.Join(err, fmt.Errorf("invalid label selector %v", selector))
		}
		labelSelectors = append(labelSelectors, l)
	}
	filteredSet := Set{}
OUTER:
	for _, obj := range toFilterSlice {
		objLabels := labels.Set(getLabels(obj))
		for _, s := range labelSelectors {
			if s.Matches(objLabels) {
				filteredSet[getName(obj)] = true
				continue OUTER
			}
		}
	}
	return filteredSet, nil
}

// extractNodeNames iterates over the provided slice of Nodes and returns a set with their names.
func extractNodeNames(nodes []corev1.Node) Set {
	nodeNames := Set{}
	for _, node := range nodes {
		nodeNames[node.GetName()] = true
	}
	return nodeNames
}
