// SPDX-License-Identifier:Apache-2.0

package layer2

import (
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
)

// arpResponder is the subset of *arpClient behavior the Announce
// uses. It exists so the ARP responders can be replaced with fakes in tests.
type arpResponder interface {
	Interface() string
	Gratuitous(ip net.IP) error
	Close() error
}

// ndpResponder is the subset of *ndpClient behavior the Announce
// uses. It exists so the NDP responders can be replaced with fakes in tests.
type ndpResponder interface {
	Interface() string
	Gratuitous(ip net.IP) error
	Watch(ip net.IP) error
	Unwatch(ip net.IP) error
	Close() error
}

// Announce is used to "announce" new IPs mapped to the node's MAC address.
type Announce struct {
	logger log.Logger

	sync.RWMutex
	nodeInterfaces []string // current local interfaces' name list
	arps           map[int]arpResponder
	ndps           map[int]ndpResponder
	ips            map[string][]IPAdvertisement // svcName -> IPAdvertisements
	ipRefcnt       map[string]int               // ip.String() -> number of uses

	watchedInterfaces sets.Set[string]
	onInterfaceChange func()

	// This channel can block - do not write to it while holding the mutex
	// to avoid deadlocking.
	spamCh        chan IPAdvertisement
	excludeRegexp *regexp.Regexp
}

// New returns an initialized Announce. If gratuitousARPInterval is positive,
// a background goroutine periodically sends gratuitous ARP/NDP for all
// announced IPs at that interval.
func New(l log.Logger, excludeRegexp *regexp.Regexp, gratuitousARPInterval time.Duration) (*Announce, error) {
	ret := &Announce{
		logger:         l,
		nodeInterfaces: []string{},
		arps:           map[int]arpResponder{},
		ndps:           map[int]ndpResponder{},
		ips:            map[string][]IPAdvertisement{},
		ipRefcnt:       map[string]int{},
		spamCh:         make(chan IPAdvertisement, 1024),
		excludeRegexp:  excludeRegexp,
	}

	// Scan once before returning, so that the speaker never reconciles a
	// service against an empty interface list right after it starts.
	ret.updateInterfaces()
	go ret.interfaceScan()
	go ret.spamLoop()
	if gratuitousARPInterval > 0 {
		level.Info(l).Log("op", "periodicGARP", "msg", "periodic gratuitous ARP enabled", "interval", gratuitousARPInterval)
		go ret.periodicGARPLoop(gratuitousARPInterval)
	}

	return ret, nil
}

func (a *Announce) interfaceScan() {
	for {
		time.Sleep(10 * time.Second)
		a.updateInterfaces()
	}
}

// WatchInterfaces replaces the list of interfaces whose arrival or removal
// requires the speaker to reconsider its announcements.
func (a *Announce) WatchInterfaces(names sets.Set[string], notify func()) {
	a.Lock()
	defer a.Unlock()
	a.watchedInterfaces = names.Clone()
	a.onInterfaceChange = notify
}

func (a *Announce) updateInterfaces() {
	ifs, err := net.Interfaces()
	if err != nil {
		level.Error(a.logger).Log("op", "getInterfaces", "error", err, "msg", "couldn't list interfaces")
		return
	}

	a.syncInterfaces(ifs)
}

func (a *Announce) syncInterfaces(ifs []net.Interface) {
	a.Lock()
	previous := a.nodeInterfaces
	a.updateResponders(ifs)
	current, watched, notify := a.nodeInterfaces, a.watchedInterfaces, a.onInterfaceChange
	a.Unlock()

	// Reconciliation reads the interface list, so notify outside the lock.
	if notify == nil || slices.Equal(previous, current) {
		return
	}
	for name := range watched {
		if slices.Contains(previous, name) != slices.Contains(current, name) {
			notify()
			return
		}
	}
}

// updateResponders runs with the announcer locked.
func (a *Announce) updateResponders(ifs []net.Interface) {
	keepARP, keepNDP := map[int]bool{}, map[int]bool{}
	curIfs := make([]string, 0, len(ifs))
	for _, intf := range ifs {
		ifi := intf

		if (a.excludeRegexp != nil) && a.excludeRegexp.MatchString(ifi.Name) {
			level.Debug(a.logger).Log("event", "announced interface to exclude", "interface", ifi.Name)
			continue
		}

		curIfs = append(curIfs, ifi.Name)
		l := log.With(a.logger, "interface", ifi.Name)
		addrs, err := ifi.Addrs()
		if err != nil {
			level.Error(l).Log("op", "getAddresses", "error", err, "msg", "couldn't get addresses for interface")
			return
		}

		if ifi.Flags&net.FlagUp == 0 {
			continue
		}
		if _, err = os.Stat("/sys/class/net/" + ifi.Name + "/master"); !os.IsNotExist(err) {
			continue
		}
		f, err := os.ReadFile("/sys/class/net/" + ifi.Name + "/flags")
		if err == nil {
			flags, _ := strconv.ParseUint(string(f)[:len(string(f))-1], 0, 32)
			// NOARP flag
			if flags&0x80 != 0 {
				continue
			}
		}
		if ifi.Flags&net.FlagBroadcast != 0 {
			keepARP[ifi.Index] = true
		}

		for _, a := range addrs {
			ipaddr, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ipaddr.IP.To4() != nil || !ipaddr.IP.IsLinkLocalUnicast() {
				continue
			}
			keepNDP[ifi.Index] = true
			break
		}

		if keepARP[ifi.Index] && a.arps[ifi.Index] == nil {
			resp, err := newARPClient(a.logger, &ifi, a.shouldAnnounce)
			if err != nil {
				level.Error(l).Log("op", "createARPResponder", "error", err, "msg", "failed to create ARP responder")
				continue
			}
			a.arps[ifi.Index] = resp
			level.Info(l).Log("event", "createARPResponder", "msg", "created ARP responder for interface")
		}
		if keepNDP[ifi.Index] && a.ndps[ifi.Index] == nil {
			resp, err := newNDPClient(a.logger, &ifi, a.shouldAnnounce)
			if err != nil {
				level.Error(l).Log("op", "createNDPResponder", "error", err, "msg", "failed to create NDP responder")
				continue
			}
			a.ndps[ifi.Index] = resp
			level.Info(l).Log("event", "createNDPResponder", "msg", "created NDP responder for interface")
		}
	}

	a.nodeInterfaces = curIfs

	for i, client := range a.arps {
		if !keepARP[i] {
			client.Close()
			delete(a.arps, i)
			level.Info(a.logger).Log("interface", client.Interface(), "event", "deleteARPResponder", "msg", "deleted ARP responder for interface")
		}
	}
	for i, client := range a.ndps {
		if !keepNDP[i] {
			client.Close()
			delete(a.ndps, i)
			level.Info(a.logger).Log("interface", client.Interface(), "event", "deleteNDPResponder", "msg", "deleted NDP responder for interface")
		}
	}
}

func (a *Announce) spamLoop() {
	// Map IP to spam stop time.
	type timedSpam struct {
		until time.Time
		IPAdvertisement
	}
	m := map[string]timedSpam{}
	// We can't create a stopped ticker, so create one with a big period to avoid ticking for nothing
	ticker := time.NewTicker(time.Hour)
	ticker.Stop()
	for {
		select {
		case s := <-a.spamCh:
			if len(m) == 0 {
				// See https://github.com/metallb/metallb/issues/172 for the 1100 choice.
				ticker.Reset(1100 * time.Millisecond)
			}
			ipStr := s.ip.String()
			_, ok := m[ipStr]
			// Set spam stop time to 5 seconds from now.
			m[ipStr] = timedSpam{time.Now().Add(5 * time.Second), s}
			if !ok {
				// Spam right away to avoid waiting up to 1100 milliseconds even if
				// it means we call gratuitous() twice in a row in a short amount of time.
				a.gratuitous(s)
			}
		case now := <-ticker.C:
			for ipStr, tSpam := range m {
				if now.After(tSpam.until) {
					// We have spammed enough - remove the IP from the map.
					delete(m, ipStr)
				} else {
					a.gratuitous(tSpam.IPAdvertisement)
				}
			}
			if len(m) == 0 {
				ticker.Stop()
			}
		}
	}
}

func (a *Announce) doSpam(adv IPAdvertisement) {
	a.spamCh <- adv
}

func (a *Announce) periodicGARPLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		a.sendPeriodicGratuitous()
	}
}

func (a *Announce) sendPeriodicGratuitous() {
	for _, adv := range a.mergedAdvertisementsPerIP() {
		a.gratuitous(adv)
	}
}

// mergedAdvertisementsPerIP returns one IPAdvertisement per unique IP,
// merging interface constraints across all advertisements for that IP:
// allInterfaces=true if any source advertisement has it, otherwise the
// union of interface sets. This ensures periodic gratuitous announcements
// reach every interface where the IP is being advertised.
func (a *Announce) mergedAdvertisementsPerIP() []IPAdvertisement {
	a.RLock()
	defer a.RUnlock()

	merged := map[string]IPAdvertisement{}
	for _, ipAdvs := range a.ips {
		for _, adv := range ipAdvs {
			ipStr := adv.ip.String()
			existing, ok := merged[ipStr]
			if !ok {
				m := adv
				if !m.allInterfaces {
					m.interfaces = m.interfaces.Clone()
				}
				merged[ipStr] = m
				continue
			}
			if existing.allInterfaces {
				continue
			}
			if adv.allInterfaces {
				existing.allInterfaces = true
				existing.interfaces = nil
			} else {
				existing.interfaces = existing.interfaces.Union(adv.interfaces)
			}
			merged[ipStr] = existing
		}
	}

	return slices.Collect(maps.Values(merged))
}

func (a *Announce) gratuitous(adv IPAdvertisement) {
	a.RLock()
	defer a.RUnlock()

	ip := adv.ip
	if a.ipRefcnt[ip.String()] <= 0 {
		// We've lost control of the IP, someone else is
		// doing announcements.
		return
	}

	if ip.To4() != nil {
		for _, client := range a.arps {
			if !adv.matchInterface(client.Interface()) {
				level.Debug(a.logger).Log("op", "gratuitousAnnounce", "skip interfaces", client.Interface())
				continue
			}
			if err := client.Gratuitous(ip); err != nil {
				level.Error(a.logger).Log("op", "gratuitousAnnounce", "error", err, "ip", ip, "msg", "failed to make gratuitous ARP announcement")
			}
		}
	} else {
		for _, client := range a.ndps {
			if !adv.matchInterface(client.Interface()) {
				level.Debug(a.logger).Log("op", "gratuitousAnnounce", "skip interfaces", client.Interface())
				continue
			}
			if err := client.Gratuitous(ip); err != nil {
				level.Error(a.logger).Log("op", "gratuitousAnnounce", "error", err, "ip", ip, "msg", "failed to make gratuitous NDP announcement")
			}
		}
	}
}

func (a *Announce) shouldAnnounce(ip net.IP, intf string) dropReason {
	a.RLock()
	defer a.RUnlock()
	ipFound := false
	for _, ipAdvertisements := range a.ips {
		for _, i := range ipAdvertisements {
			if i.ip.Equal(ip) {
				ipFound = true
				if i.matchInterface(intf) {
					return dropReasonNone
				}
			}
		}
	}
	if ipFound {
		return dropReasonNotMatchInterface
	}
	return dropReasonAnnounceIP
}

// SetBalancer adds ip to the set of announced addresses.
func (a *Announce) SetBalancer(name string, adv IPAdvertisement) {
	// Call doSpam at the end of the function without holding the lock
	defer a.doSpam(adv)
	a.Lock()
	defer a.Unlock()

	// Kubernetes may inform us that we should advertise this address multiple
	// times, so just no-op any subsequent requests.
	if ipAdvertisements, ok := a.ips[name]; ok {
		for i := range ipAdvertisements {
			if adv.ip.Equal(a.ips[name][i].ip) {
				a.ips[name][i] = adv // override in case the interface list changed
				return
			}
		}
	}
	a.ips[name] = append(a.ips[name], adv)

	a.ipRefcnt[adv.ip.String()]++
	if a.ipRefcnt[adv.ip.String()] > 1 {
		// Multiple services are using this IP, so there's nothing
		// else to do right now.
		return
	}

	for _, client := range a.ndps {
		if err := client.Watch(adv.ip); err != nil {
			level.Error(a.logger).Log("op", "watchMulticastGroup", "error", err, "ip", adv.ip, "interface", client.Interface(), "msg", "failed to watch NDP multicast group for IP, NDP responder will not respond to requests for this address")
		}
	}
}

// DeleteBalancer deletes an address from the set of addresses we should announce.
func (a *Announce) DeleteBalancer(name string) {
	a.Lock()
	defer a.Unlock()

	advs, ok := a.ips[name]
	if !ok {
		return
	}
	delete(a.ips, name)

	for _, cur := range advs {
		a.ipRefcnt[cur.ip.String()]--
		if a.ipRefcnt[cur.ip.String()] > 0 {
			// Another service is still using this IP, don't touch any
			// more things.
			continue
		}

		for _, client := range a.ndps {
			if err := client.Unwatch(cur.ip); err != nil {
				level.Error(a.logger).Log("op", "unwatchMulticastGroup", "error", err, "ip", cur.ip, "interface", client.Interface(), "msg", "failed to unwatch NDP multicast group for IP")
			}
		}
	}
}

// AnnounceName returns true when we have an announcement under name.
func (a *Announce) AnnounceName(name string) bool {
	a.RLock()
	defer a.RUnlock()
	_, ok := a.ips[name]
	return ok
}

// GetStatus expose adv status.
func (a *Announce) GetStatus(meta types.NamespacedName) []IPAdvertisement {
	a.RLock()
	defer a.RUnlock()
	return a.ips[meta.String()]
}

// GetInterfaces returns current interfaces list.
func (a *Announce) GetInterfaces() []string {
	a.Lock()
	defer a.Unlock()

	localInterfaces := make([]string, len(a.nodeInterfaces))
	copy(localInterfaces, a.nodeInterfaces)
	return localInterfaces
}

// dropReason is the reason why a layer2 protocol packet was not
// responded to.
type dropReason int

// Various reasons why a packet was dropped.
const (
	dropReasonNone dropReason = iota
	dropReasonClosed
	dropReasonError
	dropReasonARPReply
	dropReasonMessageType
	dropReasonNoSourceLL
	dropReasonEthernetDestination
	dropReasonAnnounceIP
	dropReasonNotMatchInterface
)
