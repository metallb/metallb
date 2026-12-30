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

package speakerlist

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"go.universe.tf/metallb/internal/k8s"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/hashicorp/memberlist"
)

const (
	defaultJoinInterval         = 1 * time.Minute
	defaultRetryInitialInterval = 2 * time.Second
	defaultRetryMaxInterval     = 15 * time.Second
	retryBackoffFactor          = 2
)

type memberlistClient interface {
	Members() []*memberlist.Node
	Join(existing []string) (int, error)
	Leave(timeout time.Duration) error
	Shutdown() error
}

type joinBackoff struct {
	initial time.Duration
	max     time.Duration
	next    time.Duration
}

func (b *joinBackoff) nextDelay() time.Duration {
	if b.next <= 0 {
		b.next = b.initial
	}
	delay := b.next
	if b.next > b.max/retryBackoffFactor {
		b.next = b.max
	} else {
		b.next *= retryBackoffFactor
	}
	return delay
}

func (b *joinBackoff) reset() {
	b.next = b.initial
}

// SpeakerListInfo contains information about available speaker nodes.
type SpeakerListInfo struct {
	Nodes map[string]bool
	// Disabled true indicates that the memberlist protocol is off
	Disabled bool
}

// SpeakerList represents a list of healthy speakers.
type SpeakerList struct {
	l         log.Logger
	client    *k8s.Client
	stopCh    chan struct{}
	doneCh    chan struct{}
	stopOnce  sync.Once
	namespace string
	labels    string

	joinInterval         time.Duration
	retryInitialInterval time.Duration
	retryMaxInterval     time.Duration

	disabled bool
	// The following fields are nil when memberlist is disabled.
	mlEventCh chan memberlist.NodeEvent
	ml        memberlistClient
	mlJoinCh  chan struct{}
	mlLeaveCh chan struct{}

	mlMux        sync.Mutex // Mutex for mlSpeakerIPs.
	mlSpeakerIPs []string   // Speaker pod IPs.
}

// New creates a new SpeakerList and returns a pointer to it.
func New(logger log.Logger, nodeName, bindAddr, bindPort, secret, namespace, labels string, WANNetwork bool, stopCh chan struct{}) (*SpeakerList, error) {
	sl := SpeakerList{
		l:                    logger,
		stopCh:               stopCh,
		doneCh:               make(chan struct{}),
		namespace:            namespace,
		labels:               labels,
		joinInterval:         defaultJoinInterval,
		retryInitialInterval: defaultRetryInitialInterval,
		retryMaxInterval:     defaultRetryMaxInterval,
	}

	if labels == "" || bindAddr == "" {
		level.Info(logger).Log("op", "startup", "msg", "not starting fast dead node detection (memberlist), need ml-bindaddr / ml-labels config")
		level.Info(logger).Log("op", "startup", "msg", "when memberlist is disabled, the speaker pods must run on all nodes")
		sl.disabled = true
		return &sl, nil
	}

	memberListConfig := memberlist.DefaultLANConfig()
	if WANNetwork {
		memberListConfig = memberlist.DefaultWANConfig()
	}

	loadedConfig, err := tryToLoadMemberListConfig(memberlistConfigPath, logger)
	if err != nil && !os.IsNotExist(err) {
		level.Error(logger).Log("op", "startup", "error", err, "msg", "failed to load memberlist config")
		return nil, err
	}
	if err == nil {
		memberListConfig = loadedConfig
	}

	// memberListConfig.Name MUST be equal to the spec.nodeName field of the speaker pod as we match it
	// against the nodeName field of Endpoint objects inside usableNodes().
	memberListConfig.Name = nodeName
	memberListConfig.BindAddr = bindAddr
	if bindPort != "" {
		mlport, err := strconv.Atoi(bindPort)
		if err != nil {
			level.Error(logger).Log("op", "startup", "error", "unable to parse ml-bindport", "msg", err)
			return nil, err
		}
		memberListConfig.BindPort = mlport
		memberListConfig.AdvertisePort = mlport
	}
	memberListConfig.Logger = newMemberlistLogger(sl.l)
	if secret == "" {
		level.Warn(logger).Log("op", "startup", "warning", "no ml-secret-key set, memberlist traffic will not be encrypted")
	} else {
		memberListConfig.SecretKey = secretKeyFor(secret)
	}

	// This channel is used by the Rejoin() method which runs on k8s node
	// changes. A buffered channel is used to avoid blocking the main goroutine
	// while waiting for the join operation to complete.
	sl.mlJoinCh = make(chan struct{}, 1)
	sl.mlLeaveCh = make(chan struct{}, 1)

	// ChannelEventDelegate hints that it should not block, so make mlEventCh
	// 'big'.
	// TODO: See https://github.com/metallb/metallb/issues/716
	sl.mlEventCh = make(chan memberlist.NodeEvent, 1024)
	memberListConfig.Events = &memberlist.ChannelEventDelegate{Ch: sl.mlEventCh}

	ml, err := memberlist.Create(memberListConfig)
	if err != nil {
		level.Error(logger).Log("op", "startup", "error", err, "msg", "failed to create memberlist")
		return nil, err
	}

	sl.ml = ml

	return &sl, nil
}

// secretKeyFor derives memberlist's 32 byte AES key from the configured secret.
func secretKeyFor(secret string) []byte {
	key := sha256.Sum256([]byte(secret))
	return key[:]
}

// Start initializes the SpeakerList. This functions must be called before using
// other SpeakerList methods.
func (sl *SpeakerList) Start(client *k8s.Client) {
	// TODO: The k8s client parameter should ideally be a parameter to
	// New(). However, that is not possible today because:
	//
	// 1. The newController() function takes the sList as param[1]
	// 2. The newController() function uses the sList param to create the layer 2 controller[2]
	// 3. The new Kubernetes client uses the created controller to set the callbacks[3]
	//
	// Then, we have a dependency cycle if we add the Kubernetes client to speakerlist.New():
	//
	// 1. To create a Kubernetes client we need a controller
	// 2. The newController() function uses the sList param to create the layer 2 controller[2]
	// 3. The new Kubernetes client uses the created controller to set the callbacks[3]
	//
	// We should probably move the speakerlist code to be an implementation
	// detail of the Layer 2 controller and, when doing so, try to fix this
	// problem.
	//
	// [1]: https://github.com/metallb/metallb/pull/662/files#diff-60053ad6fecb5a3cfabb6f3d9e720899R109
	// [2]: https://github.com/metallb/metallb/pull/662/files#diff-60053ad6fecb5a3cfabb6f3d9e720899L232-L251
	// [3]: https://github.com/metallb/metallb/pull/662/files#diff-60053ad6fecb5a3cfabb6f3d9e720899L160-L162

	sl.client = client

	if sl.ml == nil {
		return
	}

	// Initialize sl.mlSpeakerIPs.
	iplist, err := sl.mlSpeakers()
	if err != nil {
		level.Error(sl.l).Log("op", "memberDiscovery", "error", err, "msg", "failed to get pod IPs")
		iplist = nil
	}

	sl.mlMux.Lock()
	sl.mlSpeakerIPs = iplist
	sl.mlMux.Unlock()

	// Update mlSpeakerIPs in the background.
	go sl.updateSpeakerIPs()

	go sl.memberlistWatchEvents()
	go sl.joinMembers()
}

// updateSpeakerIPs runs forever updating the sl.mlSpeakerIPs slice with the
// IPs of all the speaker pods. As the function queries the API server, it waits at
// least 5 minutes between queries to avoid self-induced API server DoS (should
// be treated with care).
func (sl *SpeakerList) updateSpeakerIPs() {
	for {
		// This either stops the loop or makes sure to wait at least 5
		// minutes before making another call to sl.mlSpeakers(), which
		// queries the API server.
		select {
		case <-sl.stopCh:
			return
		case <-sl.doneCh:
			return
		case <-time.After(5 * time.Minute):
			// This blocks until the API server responds.
			iplist, err := sl.mlSpeakers()
			if err != nil {
				level.Error(sl.l).Log("op", "memberDiscovery", "error", err, "msg", "failed to get pod IPs")
				continue
			}

			sl.mlMux.Lock()
			sl.mlSpeakerIPs = iplist
			sl.mlMux.Unlock()
		}
	}
}

func (sl *SpeakerList) mlSpeakers() ([]string, error) {
	// This call blocks until we get a response from the API server.
	// In the client-go version we are using, there is no way to use a
	// context. Newer versions of client-go support using a context
	// in the call sl.client.PodIPs() is using.
	//
	// TODO: When updating client-go, this code can be simplified by using a
	// context in the following way:
	// If we use a context, we can specify a timeout and then there is no need to
	// run mlUpdateSpeaker() in the background. We could then call
	// this function from mlJoin() with a context (timeout) and use
	// sl.mlSpeakerIPs on failure. On success, we could update
	// sl.mlSpeakerIPs with the response and continue to do the join.
	iplist, err := sl.client.PodIPs(sl.namespace, sl.labels)
	if err != nil {
		return nil, err
	}

	return iplist, nil
}

func (sl *SpeakerList) joinIntervals() (join, retryInitial, retryMax time.Duration) {
	join = sl.joinInterval
	if join <= 0 {
		join = defaultJoinInterval
	}
	retryInitial = sl.retryInitialInterval
	if retryInitial <= 0 {
		retryInitial = defaultRetryInitialInterval
	}
	retryMax = sl.retryMaxInterval
	if retryMax <= 0 {
		retryMax = defaultRetryMaxInterval
	}
	if retryMax < retryInitial {
		retryMax = retryInitial
	}
	return join, retryInitial, retryMax
}

func (sl *SpeakerList) joinMembers() {
	// Every one minute, try to rejoin in steady state. When known speaker IPs
	// are missing from memberlist (for example after a peer leaves or a partial
	// join), retry with bounded exponential backoff until all expected speakers
	// are members again.
	// Discovering new IPs (updated by sl.updateSpeakerIPs()) might take a while
	// longer.
	joinInterval, retryInitial, retryMax := sl.joinIntervals()
	backoff := joinBackoff{
		initial: retryInitial,
		max:     retryMax,
	}

	retrying := false
	nextFire := time.Now().Add(joinInterval)
	timer := time.NewTimer(joinInterval)
	defer timer.Stop()

	schedule := func(d time.Duration) {
		nextFire = time.Now().Add(d)
		timer.Reset(d)
	}

	for {
		select {
		case <-sl.stopCh:
			return
		case <-sl.doneCh:
			return
		case <-timer.C:
			if sl.mlJoin() {
				retrying = false
				backoff.reset()
				schedule(joinInterval)
			} else {
				retrying = true
				schedule(backoff.nextDelay())
			}
		case <-sl.mlJoinCh:
			backoff.reset()
			if sl.mlJoin() {
				retrying = false
				schedule(joinInterval)
			} else {
				retrying = true
				schedule(backoff.nextDelay())
			}
		case <-sl.mlLeaveCh:
			if !retrying || time.Until(nextFire) > backoff.initial {
				backoff.reset()
				retrying = true
				schedule(backoff.nextDelay())
			}
		}
	}
}

func (sl *SpeakerList) members() map[string]struct{} {
	members := make(map[string]struct{})

	for _, node := range sl.ml.Members() {
		ip := node.Addr.String()
		members[ip] = struct{}{}
	}

	return members
}

// mlJoin joins speaker pods that are not members of this cluster
// to the cluster. It performs a memberlist.Join() with the IPs in
// mlSpeakerIPs that are not members of the cluster. It returns true
// when all known speaker IPs are joined and false if any join failed
// or was partial.
func (sl *SpeakerList) mlJoin() bool {
	// IPs to be joined to the memberlist cluster.
	var joinIPs []string

	members := sl.members()

	sl.mlMux.Lock()
	for _, ip := range sl.mlSpeakerIPs {
		if ip == "" {
			continue
		}
		// If an IP is not a member of the cluster, add it to joinIPs.
		if _, isMember := members[ip]; !isMember {
			joinIPs = append(joinIPs, ip)
		}
	}
	sl.mlMux.Unlock()

	if len(joinIPs) == 0 {
		// Not logging here to avoid spamming the logs.
		return true
	}

	nr, err := sl.ml.Join(joinIPs)
	if err != nil || nr != len(joinIPs) {
		level.Error(sl.l).Log("op", "memberDiscovery", "msg", "partial join", "joined", nr, "expected", len(joinIPs), "error", err)
		return false
	}

	// Join counts completed push-pull exchanges, which can succeed while a
	// peer marked dead locally has not yet refuted its incarnation. Keep
	// retrying until every attempted IP appears in current membership.
	members = sl.members()
	for _, ip := range joinIPs {
		if _, isMember := members[ip]; !isMember {
			level.Debug(sl.l).Log("op", "memberDiscovery", "msg", "peer not yet in memberlist after join", "ip", ip)
			return false
		}
	}

	level.Info(sl.l).Log("op", "Member detection", "msg", "memberlist join successfully", "number of other nodes", nr)
	return true
}

func (sl *SpeakerList) notifyNodeLeave() {
	if sl.mlLeaveCh == nil {
		return
	}

	select {
	case sl.mlLeaveCh <- struct{}{}:
	default:
	}
}

// Rejoin initiates a discovery and joins all the speakers to the memberlist
// cluster.
func (sl *SpeakerList) Rejoin() {
	if sl.ml == nil {
		return
	}

	select {
	case sl.mlJoinCh <- struct{}{}:
		level.Info(sl.l).Log("op", "memberDiscovery", "msg", "triggering discovery")
	default:
		level.Debug(sl.l).Log("op", "memberDiscovery", "msg", "previous discovery in progress - doing nothing")
	}
}

// UsableSpeakers returns a map of usable speaker nodes.
func (sl *SpeakerList) UsableSpeakers() SpeakerListInfo {
	if sl.ml == nil {
		return SpeakerListInfo{
			Nodes:    nil,
			Disabled: true,
		}
	}

	activeNodes := map[string]bool{}
	for _, n := range sl.ml.Members() {
		activeNodes[n.Name] = true
	}

	return SpeakerListInfo{
		Nodes:    activeNodes,
		Disabled: false,
	}
}

// Stop stops the SpeakerList.
func (sl *SpeakerList) Stop() {
	if sl.ml == nil {
		return
	}

	sl.stopOnce.Do(func() {
		if sl.doneCh != nil {
			close(sl.doneCh)
		}

		level.Info(sl.l).Log("op", "shutdown", "msg", "leaving memberlist cluster")
		err := sl.ml.Leave(time.Second)
		level.Info(sl.l).Log("op", "shutdown", "msg", "left memberlist cluster", "error", err)
		err = sl.ml.Shutdown()
		level.Info(sl.l).Log("op", "shutdown", "msg", "memberlist shutdown", "error", err)
	})
}

func event2String(e memberlist.NodeEventType) string {
	return []string{"NodeJoin", "NodeLeave", "NodeUpdate"}[e]
}

func (sl *SpeakerList) memberlistWatchEvents() {
	for {
		select {
		case e := <-sl.mlEventCh:
			level.Info(sl.l).Log("msg", "node event - forcing sync", "node addr", e.Node.Addr, "node name", e.Node.Name, "node event", event2String(e.Event))
			if sl.client != nil && sl.client.ForceSync != nil {
				sl.client.ForceSync()
			}
			if e.Event == memberlist.NodeLeave {
				sl.notifyNodeLeave()
			}
		case <-sl.stopCh:
			return
		case <-sl.doneCh:
			return
		}
	}
}

// memberlistConfigPath is the well-known path where an optional memberlist
// configuration file may be mounted (e.g. from a ConfigMap).
const memberlistConfigPath = "/etc/metallb/memberlist/config.json"

// memberlistFileConfig is the complete set of memberlist.Config fields exposed
// for external configuration via a ConfigMap file. All fields are required when
// the file is present — omitting a field is an error. Duration values must use
// Go duration string format (e.g. "5s", "200ms").
type memberlistFileConfig struct {
	TCPTimeout              string `json:"TCPTimeout"`
	IndirectChecks          int    `json:"IndirectChecks"`
	RetransmitMult          int    `json:"RetransmitMult"`
	SuspicionMult           int    `json:"SuspicionMult"`
	SuspicionMaxTimeoutMult int    `json:"SuspicionMaxTimeoutMult"`
	PushPullInterval        string `json:"PushPullInterval"`
	ProbeTimeout            string `json:"ProbeTimeout"`
	ProbeInterval           string `json:"ProbeInterval"`
	DisableTcpPings         bool   `json:"DisableTcpPings"`
	AwarenessMaxMultiplier  int    `json:"AwarenessMaxMultiplier"`
	GossipNodes             int    `json:"GossipNodes"`
	GossipInterval          string `json:"GossipInterval"`
	GossipToTheDeadTime     string `json:"GossipToTheDeadTime"`
	GossipVerifyIncoming    bool   `json:"GossipVerifyIncoming"`
	GossipVerifyOutgoing    bool   `json:"GossipVerifyOutgoing"`
	EnableCompression       bool   `json:"EnableCompression"`
	HandoffQueueDepth       int    `json:"HandoffQueueDepth"`
	UDPBufferSize           int    `json:"UDPBufferSize"`
	QueueCheckInterval      string `json:"QueueCheckInterval"`
}

// tryToLoadMemberListConfig attempts to load memberlist configuration from the
// given path. Returns the parsed config on success, or an error if reading or
// parsing fails.
func tryToLoadMemberListConfig(path string, logger log.Logger) (*memberlist.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	level.Info(logger).Log("op", "startup", "msg", "loading memberlist config from file", "path", path)

	var fc memberlistFileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return nil, fmt.Errorf("parsing memberlist config file %s: %w", path, err)
	}

	cfg := memberlist.DefaultLANConfig()
	cfg.IndirectChecks = fc.IndirectChecks
	cfg.RetransmitMult = fc.RetransmitMult
	cfg.SuspicionMult = fc.SuspicionMult
	cfg.SuspicionMaxTimeoutMult = fc.SuspicionMaxTimeoutMult
	cfg.GossipNodes = fc.GossipNodes
	cfg.AwarenessMaxMultiplier = fc.AwarenessMaxMultiplier
	cfg.HandoffQueueDepth = fc.HandoffQueueDepth
	cfg.UDPBufferSize = fc.UDPBufferSize
	cfg.DisableTcpPings = fc.DisableTcpPings
	cfg.GossipVerifyIncoming = fc.GossipVerifyIncoming
	cfg.GossipVerifyOutgoing = fc.GossipVerifyOutgoing
	cfg.EnableCompression = fc.EnableCompression

	for _, item := range []struct {
		dst *time.Duration
		src string
		key string
	}{
		{&cfg.TCPTimeout, fc.TCPTimeout, "TCPTimeout"},
		{&cfg.PushPullInterval, fc.PushPullInterval, "PushPullInterval"},
		{&cfg.ProbeTimeout, fc.ProbeTimeout, "ProbeTimeout"},
		{&cfg.ProbeInterval, fc.ProbeInterval, "ProbeInterval"},
		{&cfg.GossipInterval, fc.GossipInterval, "GossipInterval"},
		{&cfg.GossipToTheDeadTime, fc.GossipToTheDeadTime, "GossipToTheDeadTime"},
		{&cfg.QueueCheckInterval, fc.QueueCheckInterval, "QueueCheckInterval"},
	} {
		d, err := time.ParseDuration(item.src)
		if err != nil {
			return nil, fmt.Errorf("parsing %s %q in memberlist config file: %w", item.key, item.src, err)
		}
		*item.dst = d
	}

	return cfg, nil
}
