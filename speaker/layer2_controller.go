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

package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net"
	"sort"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	"go.universe.tf/metallb/internal/config"
	"go.universe.tf/metallb/internal/k8s/epslices"
	k8snodes "go.universe.tf/metallb/internal/k8s/nodes"
	"go.universe.tf/metallb/internal/layer2"
)

const (
	annotationAllowSharedIP           = "metallb.io/allow-shared-ip"
	deprecatedAnnotationAllowSharedIP = "metallb.universe.tf/allow-shared-ip"
)

var errNoMatchingInterfaces = errors.New("no matching interfaces for L2 announcement")

type layer2Controller struct {
	announcer       *layer2.Announce
	myNode          string
	ignoreExcludeLB bool
	sList           SpeakerList
	onStatusChange  func(types.NamespacedName)
	forceSync       func()
}

func (c *layer2Controller) SetConfig(_ log.Logger, cfg *config.Config) error {
	interfaces := sets.New[string]()
	for _, pool := range cfg.Pools.ByName {
		for _, ad := range l2AdsForNode(pool.L2Advertisements, c.myNode) {
			interfaces.Insert(ad.Interfaces...)
		}
	}
	c.announcer.WatchInterfaces(interfaces, c.forceSync)
	return nil
}

// nodesWithEndpoint returns all nodes that have at least one fully ready
// endpoint on them and that have a speaker according to the speaker map param.
func nodesWithEndpoint(eps []discovery.EndpointSlice, speakers map[string]bool) []string {
	usable := map[string]bool{}
	for _, slice := range eps {
		for _, ep := range slice.Endpoints {
			if !epslices.EndpointCanServe(ep.Conditions) {
				continue
			}
			if ep.NodeName == nil {
				continue
			}
			nodeName := *ep.NodeName
			if hasSpeaker := speakers[nodeName]; !hasSpeaker {
				continue
			}
			if _, ok := usable[nodeName]; !ok {
				usable[nodeName] = true
			}
		}
	}

	var ret []string
	for node, ok := range usable {
		if ok {
			ret = append(ret, node)
		}
	}

	return ret
}

func (c *layer2Controller) ShouldAnnounce(l log.Logger, name string, toAnnounce []net.IP, pool *config.Pool, svc *v1.Service, eps []discovery.EndpointSlice, nodes map[string]*v1.Node) string {
	if !activeEndpointExists(eps) { // no active endpoints, just return
		level.Debug(l).Log("event", "shouldannounce", "protocol", "l2", "message", "failed no active endpoints", "service", name)
		return "notOwner"
	}

	adsForService := l2AdsForService(pool.L2Advertisements, svc)

	if serviceHasSharedIP(svc) && adsHaveServiceSelectors(adsForService) {
		level.Warn(l).Log("event", "skipping should announce l2", "service", name,
			"reason", "allow-shared-ip is incompatible with serviceSelectors on L2 advertisements")
		return "sharedIPWithServiceSelector"
	}

	if !adsMatchNodeL2(adsForService, c.myNode) {
		level.Debug(l).Log("event", "skipping should announce l2", "service", name, "reason", "no advertisement matching service on my node")
		return "noMatchingAdvertisement"
	}

	// All service-matching ads (not filtered by node) so every speaker
	// evaluates the same candidate set and the election is deterministic.
	speakerMap := c.speakersForAds(l, name, adsForService, nodes)
	availableNodes := nodesWithActiveSpeakers(speakerMap)
	if svc.Spec.ExternalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal {
		availableNodes = nodesWithEndpoint(eps, speakerMap)
	}

	if len(availableNodes) == 0 {
		level.Debug(l).Log("event", "skipping should announce l2", "service", name, "reason", "no available nodes")
		return "notOwner"
	}

	level.Debug(l).Log("event", "shouldannounce", "protocol", "l2", "nodes", availableNodes, "service", name)

	// Using the first IP should work for both single and dual stack.
	ipString := toAnnounce[0].String()
	sortL2Candidates(availableNodes, ipString, preferredScoresFor(adsForService))

	// Are we first in the list? If so, we win and should announce.
	if len(availableNodes) > 0 && availableNodes[0] == c.myNode {
		return ""
	}

	// Either not eligible, or lost the election entirely.
	return "notOwner"
}

func (c *layer2Controller) SetBalancer(l log.Logger, name string, lbIPs []net.IP, pool *config.Pool, client service, svc *v1.Service) error {
	ifs := c.announcer.GetInterfaces()
	if len(ifs) == 0 {
		// The node's interfaces are not known yet. Return an error so the
		// service is retried, instead of announcing it without responders or
		// giving up on it until it changes.
		return fmt.Errorf("no network interfaces known yet, cannot announce %s", name)
	}
	announced := false
	allAdsForService := l2AdsForService(pool.L2Advertisements, svc)
	myAdsForService := l2AdsForNode(allAdsForService, c.myNode)
	for _, lbIP := range lbIPs {
		ipAdv := ipAdvertisementFor(lbIP, myAdsForService)
		if !ipAdv.MatchInterfaces(ifs...) {
			level.Warn(l).Log("op", "SetBalancer", "protocol", "layer2", "service", name, "IPAdvertisement", ipAdv,
				"localIfs", ifs, "msg", "the specified interfaces used to announce LB IP don't exist")
			client.Errorf(svc, "announceFailed", "the interfaces specified by LB IP %q doesn't exist in assigned node %q with protocol %q", lbIP.String(), c.myNode, config.Layer2)
			continue
		}
		c.announcer.SetBalancer(name, ipAdv)
		announced = true
	}
	if !announced {
		return errNoMatchingInterfaces
	}
	c.onStatusChange(types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace})
	return nil
}

func (c *layer2Controller) DeleteBalancer(l log.Logger, name, reason string) error {
	if !c.announcer.AnnounceName(name) {
		return nil
	}
	c.announcer.DeleteBalancer(name)

	svcNamespace, svcName, err := cache.SplitMetaNamespaceKey(name)
	if err != nil {
		level.Warn(l).Log("op", "DeleteBalancer", "protocol", "layer2", "service", name, "msg", "failed to split key", "err", err)
		return err
	}
	c.onStatusChange(types.NamespacedName{Name: svcName, Namespace: svcNamespace})
	return nil
}

func (c *layer2Controller) SetNode(l log.Logger, n *v1.Node) error {
	if c.myNode != n.Name {
		return nil
	}
	c.sList.Rejoin()
	return nil
}

func (c *layer2Controller) SetEventCallback(callback func(interface{})) {
	c.forceSync = func() { callback(nil) }
}

// sortL2Candidates orders the candidate nodes deterministically across the
// cluster: highest preference score first, then sha256(node + "#" + ip) as a
// stable tie-break. A nil scores map falls back to pure hash ordering.
func sortL2Candidates(candidates []string, ip string, scores map[string]int64) {
	sort.Slice(candidates, func(i, j int) bool {
		si, sj := scores[candidates[i]], scores[candidates[j]]
		if si != sj {
			return si > sj
		}
		hi := sha256.Sum256([]byte(candidates[i] + "#" + ip))
		hj := sha256.Sum256([]byte(candidates[j] + "#" + ip))
		return bytes.Compare(hi[:], hj[:]) < 0
	})
}

// preferredScoresFor sums per-advertisement preference weights across
// all ads applicable to a service. Returns nil when no ad carries
// preferences. Callers must tolerate a nil map; reads return zero.
func preferredScoresFor(ads []*config.L2Advertisement) map[string]int64 {
	scores := map[string]int64{}
	for _, ad := range ads {
		for node, weight := range ad.PreferredNodes {
			scores[node] += weight
		}
	}
	if len(scores) == 0 {
		return nil
	}
	return scores
}

func ipAdvertisementFor(ip net.IP, l2Advertisements []*config.L2Advertisement) layer2.IPAdvertisement {
	ifs := sets.Set[string]{}
	for _, l2 := range l2Advertisements {
		if l2.AllInterfaces {
			return layer2.NewIPAdvertisement(ip, true, sets.Set[string]{})
		}
		ifs = ifs.Insert(l2.Interfaces...)
	}
	return layer2.NewIPAdvertisement(ip, false, ifs)
}

// nodesWithActiveSpeakers returns the list of nodes with active speakers.
func nodesWithActiveSpeakers(speakers map[string]bool) []string {
	var ret []string
	for node := range speakers {
		ret = append(ret, node)
	}
	return ret
}

// activeEndpointExists returns true if at least one endpoint is active.
func activeEndpointExists(eps []discovery.EndpointSlice) bool {
	for _, slice := range eps {
		for _, ep := range slice.Endpoints {
			if !epslices.EndpointCanServe(ep.Conditions) {
				continue
			}
			return true
		}
	}
	return false
}

func adsMatchNodeL2(ads []*config.L2Advertisement, node string) bool {
	for _, ad := range ads {
		if ad.Nodes[node] {
			return true
		}
	}
	return false
}

// l2AdsForService returns the L2 advertisements matching the service.
func l2AdsForService(ads []*config.L2Advertisement, svc *v1.Service) []*config.L2Advertisement {
	var result []*config.L2Advertisement
	svcLabels := labels.Set(svc.Labels)
	for _, ad := range ads {
		if len(ad.ServiceSelectors) == 0 {
			result = append(result, ad)
			continue
		}

		for _, sel := range ad.ServiceSelectors {
			if sel.Matches(svcLabels) {
				result = append(result, ad)
				break
			}
		}
	}
	return result
}

// l2AdsForNode returns the subset of ads that match the given node.
func l2AdsForNode(ads []*config.L2Advertisement, node string) []*config.L2Advertisement {
	var result []*config.L2Advertisement
	for _, ad := range ads {
		if ad.Nodes[node] {
			result = append(result, ad)
		}
	}
	return result
}

func serviceHasSharedIP(svc *v1.Service) bool {
	if svc.Annotations == nil {
		return false
	}
	if _, ok := svc.Annotations[annotationAllowSharedIP]; ok {
		return true
	}
	if _, ok := svc.Annotations[deprecatedAnnotationAllowSharedIP]; ok {
		return true
	}
	return false
}

func adsHaveServiceSelectors(ads []*config.L2Advertisement) bool {
	for _, ad := range ads {
		if len(ad.ServiceSelectors) > 0 {
			return true
		}
	}
	return false
}

func (c *layer2Controller) speakersForAds(l log.Logger, name string, ads []*config.L2Advertisement, nodes map[string]*v1.Node) map[string]bool {
	sl := c.sList.UsableSpeakers()
	eligibleNodes := maps.Keys(sl.Nodes)
	if sl.Disabled {
		// when memberlist is disabled we consider all nodes eligible under the assumption that
		// there is a speaker pod running on all nodes.
		eligibleNodes = maps.Keys(nodes)
	}
	res := map[string]bool{}
	for s := range eligibleNodes {
		if k8snodes.IsNetworkUnavailable(nodes[s]) {
			level.Debug(l).Log("event", "skipping should announce l2", "service", name, "reason", "speaker's node has NodeNetworkUnavailable condition")
			continue
		}

		if !c.ignoreExcludeLB && k8snodes.IsNodeExcludedFromBalancers(nodes[s]) {
			level.Debug(l).Log("event", "skipping should announce l2", "service", name, "reason", "speaker's node has labeled 'node.kubernetes.io/exclude-from-external-load-balancers'")
			continue
		}

		if adsMatchNodeL2(ads, s) {
			res[s] = true
		}
	}
	return res
}
