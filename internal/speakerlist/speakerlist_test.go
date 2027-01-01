// SPDX-License-Identifier:Apache-2.0

package speakerlist

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/hashicorp/memberlist"
	"go.universe.tf/metallb/internal/k8s"
)

type fakeMemberlist struct {
	mu               sync.Mutex
	members          map[string]*memberlist.Node
	reachable        map[string]bool
	joinWithoutAlive bool
	joinCalls        [][]string
	joinTimes        []time.Time
	joinCh           chan []string
	membersCh        chan int
	leaveCalls       int
	shutCalls        int
}

func newFakeMemberlist(initialMembers ...string) *fakeMemberlist {
	fm := &fakeMemberlist{
		members:   make(map[string]*memberlist.Node),
		reachable: make(map[string]bool),
		joinCh:    make(chan []string, 64),
		membersCh: make(chan int, 128),
	}
	for _, ip := range initialMembers {
		fm.addMember(ip)
		fm.setReachable(ip, true)
	}
	return fm
}

func (f *fakeMemberlist) Members() []*memberlist.Node {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]*memberlist.Node, 0, len(f.members))
	for _, n := range f.members {
		out = append(out, n)
	}
	select {
	case f.membersCh <- len(out):
	default:
	}
	return out
}

func (f *fakeMemberlist) Join(existing []string) (int, error) {
	f.mu.Lock()
	ips := slices.Clone(existing)
	f.joinCalls = append(f.joinCalls, ips)
	f.joinTimes = append(f.joinTimes, time.Now())

	joined := 0
	for _, ip := range existing {
		if f.reachable[ip] {
			if !f.joinWithoutAlive {
				f.members[ip] = &memberlist.Node{Name: ip, Addr: net.ParseIP(ip)}
			}
			joined++
		}
	}
	var err error
	if joined == 0 && len(existing) > 0 {
		err = errors.New("connection timed out")
	}
	select {
	case f.joinCh <- ips:
	default:
	}
	f.mu.Unlock()

	// Matches hashicorp/memberlist.Join: returns nil error when at least one peer joins.
	return joined, err
}

func (f *fakeMemberlist) setJoinWithoutAlive(suppress bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.joinWithoutAlive = suppress
}

func (f *fakeMemberlist) Leave(time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leaveCalls++
	return nil
}

func (f *fakeMemberlist) Shutdown() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutCalls++
	return nil
}

func (f *fakeMemberlist) removeMember(ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.members, ip)
}

func (f *fakeMemberlist) addMember(ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members[ip] = &memberlist.Node{Name: ip, Addr: net.ParseIP(ip)}
}

func (f *fakeMemberlist) setReachable(ip string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reachable[ip] = ok
}

func (f *fakeMemberlist) joinCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.joinCalls)
}

func (f *fakeMemberlist) hasMember(ip string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.members[ip]
	return ok
}

func newTestSpeakerList(ml memberlistClient, client *k8s.Client, speakerIPs []string, joinInterval, retryInitial, retryMax time.Duration) *SpeakerList {
	return &SpeakerList{
		l:                    log.NewNopLogger(),
		client:               client,
		stopCh:               make(chan struct{}),
		doneCh:               make(chan struct{}),
		joinInterval:         joinInterval,
		retryInitialInterval: retryInitial,
		retryMaxInterval:     retryMax,
		mlEventCh:            make(chan memberlist.NodeEvent, 16),
		ml:                   ml,
		mlJoinCh:             make(chan struct{}, 1),
		mlLeaveCh:            make(chan struct{}, 1),
		mlSpeakerIPs:         slices.Clone(speakerIPs),
	}
}

func waitForJoin(t *testing.T, ch <-chan []string, timeout time.Duration) []string {
	t.Helper()
	select {
	case ips := <-ch:
		return ips
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for memberlist Join", timeout)
		return nil
	}
}

func drainJoins(ch <-chan []string) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func waitForMembers(t *testing.T, fm *fakeMemberlist, ips ...string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		allPresent := true
		for _, ip := range ips {
			if !fm.hasMember(ip) {
				allPresent = false
				break
			}
		}
		if allPresent {
			return
		}
		select {
		case <-fm.joinCh:
		case <-deadline:
			t.Fatalf("timed out waiting for members %v, current=%v", ips, fm.Members())
		}
	}
}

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

func TestJoinBackoff(t *testing.T) {
	b := joinBackoff{
		initial: 2 * time.Second,
		max:     15 * time.Second,
	}

	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		15 * time.Second,
		15 * time.Second,
	}
	for i, w := range want {
		if got := b.nextDelay(); got != w {
			t.Fatalf("step %d: got %s, want %s", i, got, w)
		}
	}

	b.reset()
	if got := b.nextDelay(); got != 2*time.Second {
		t.Fatalf("after reset: got %s, want %s", got, 2*time.Second)
	}
	if got := b.nextDelay(); got != 4*time.Second {
		t.Fatalf("second step after reset: got %s, want %s", got, 4*time.Second)
	}
}

func TestFastRejoinOnPartitionHeal(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	fm := newFakeMemberlist(allIPs...)
	forceSyncCh := make(chan struct{}, 8)
	fc := &k8s.Client{
		ForceSync: func() {
			select {
			case forceSyncCh <- struct{}{}:
			default:
			}
		},
	}

	sl := newTestSpeakerList(fm, fc, allIPs, 10*time.Second, 15*time.Millisecond, 60*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sl.memberlistWatchEvents()
	}()
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	// Simulate network partition: peers leave and become unreachable.
	fm.removeMember("10.0.0.2")
	fm.removeMember("10.0.0.3")
	fm.setReachable("10.0.0.2", false)
	fm.setReachable("10.0.0.3", false)

	sl.mlEventCh <- memberlist.NodeEvent{
		Event: memberlist.NodeLeave,
		Node:  &memberlist.Node{Name: "node-b", Addr: net.ParseIP("10.0.0.2")},
	}
	sl.mlEventCh <- memberlist.NodeEvent{
		Event: memberlist.NodeLeave,
		Node:  &memberlist.Node{Name: "node-c", Addr: net.ParseIP("10.0.0.3")},
	}

	// Verify ForceSync was triggered by NodeLeave.
	select {
	case <-forceSyncCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ForceSync on NodeLeave")
	}

	// Expect fast join attempts well before the 10s steady-state interval.
	ips := waitForJoin(t, fm.joinCh, time.Second)
	slices.Sort(ips)
	if !slices.Equal(ips, []string{"10.0.0.2", "10.0.0.3"}) {
		t.Fatalf("first join IPs = %v, want [10.0.0.2 10.0.0.3]", ips)
	}
	waitForJoin(t, fm.joinCh, time.Second)

	// Heal the partition and confirm quick merge without waiting for the 10s interval.
	healStart := time.Now()
	fm.setReachable("10.0.0.2", true)
	fm.setReachable("10.0.0.3", true)

	waitForMembers(t, fm, "10.0.0.2", "10.0.0.3")
	if elapsed := time.Since(healStart); elapsed > time.Second {
		t.Fatalf("rejoin after partition heal took %s, expected < 1s", elapsed)
	}
}

func TestRejoinReturnsToSteadyStateWhenHealthy(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2"}
	fm := newFakeMemberlist("10.0.0.1")
	fm.setReachable("10.0.0.2", false)

	sl := newTestSpeakerList(fm, nil, allIPs, 5*time.Second, 15*time.Millisecond, 40*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	// Initial Rejoin fails and enters fast retry.
	sl.Rejoin()
	waitForJoin(t, fm.joinCh, time.Second)
	waitForJoin(t, fm.joinCh, time.Second)

	// Peer recovers and joins on the next fast retry.
	// Wait until mlJoin's post-join Members() check observes the peer before
	// checking the steady-state quiet window.
	drainIntCh(fm.membersCh)
	fm.setReachable("10.0.0.2", true)
	waitForMemberCount(t, fm.membersCh, 2)

	// Drain any buffered pre-heal notification and ensure no fast-retry churn continues.
	drainJoins(fm.joinCh)
	countAfterHeal := fm.joinCount()
	select {
	case ips := <-fm.joinCh:
		t.Fatalf("unexpected extra join after returning to steady state: %v", ips)
	case <-time.After(150 * time.Millisecond):
	}
	if got := fm.joinCount(); got != countAfterHeal {
		t.Fatalf("join count grew from %d to %d after returning to steady state", countAfterHeal, got)
	}

	// Also verify recovery via external gossip (peer added to Members without Join).
	fm.removeMember("10.0.0.2")
	fm.setReachable("10.0.0.2", false)
	sl.Rejoin()
	waitForJoin(t, fm.joinCh, time.Second)

	// Peer reappears in memberlist directly (for example via another speaker's join).
	// Wait until joinMembers observes the restored membership before checking the quiet window.
	drainIntCh(fm.membersCh)
	fm.addMember("10.0.0.2")
	waitForMemberCount(t, fm.membersCh, 2)
	drainJoins(fm.joinCh)
	countBeforeQuiet := fm.joinCount()
	select {
	case ips := <-fm.joinCh:
		t.Fatalf("unexpected join when peer already in Members: %v", ips)
	case <-time.After(150 * time.Millisecond):
	}
	if got := fm.joinCount(); got != countBeforeQuiet {
		t.Fatalf("join count grew from %d to %d when peer was already present", countBeforeQuiet, got)
	}
}

func drainIntCh(ch chan int) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func waitForMemberCount(t *testing.T, ch chan int, want int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for Members() check with count %d", want)
		}
	}
}

func TestEmptySpeakerIPSkipped(t *testing.T) {
	allIPs := []string{"10.0.0.1", ""}
	fm := newFakeMemberlist("10.0.0.1")

	sl := newTestSpeakerList(fm, nil, allIPs, 5*time.Second, 15*time.Millisecond, 40*time.Millisecond)

	if !sl.mlJoin() {
		t.Fatalf("expected mlJoin to succeed when only an empty pod IP is absent")
	}
	if got := fm.joinCount(); got != 0 {
		t.Fatalf("expected 0 Join calls from synchronous mlJoin for empty pod IP, got %d", got)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	drainIntCh(fm.membersCh)
	sl.Rejoin()
	waitForMemberCount(t, fm.membersCh, 1)
	select {
	case ips := <-fm.joinCh:
		t.Fatalf("expected empty pod IP to be skipped, got join for %v", ips)
	case <-time.After(120 * time.Millisecond):
	}
	if got := fm.joinCount(); got != 0 {
		t.Fatalf("expected 0 Join calls for empty pod IP, got %d", got)
	}
}

func TestJoinRetriesUntilPeerAppearsInMembers(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2"}
	fm := newFakeMemberlist("10.0.0.1")
	fm.setReachable("10.0.0.2", true)
	fm.setJoinWithoutAlive(true)

	sl := newTestSpeakerList(fm, nil, allIPs, 5*time.Second, 15*time.Millisecond, 50*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	// First Join succeeds at push-pull transport level, but peer is not yet alive in Members().
	// joinMembers must stay in fast retry rather than sleeping for 5s.
	sl.Rejoin()
	waitForJoin(t, fm.joinCh, time.Second)
	waitForJoin(t, fm.joinCh, time.Second)

	// Once peer refutes and appears in Members(), backoff ends cleanly.
	drainIntCh(fm.membersCh)
	fm.setJoinWithoutAlive(false)
	waitForMemberCount(t, fm.membersCh, 2)
	drainJoins(fm.joinCh)
	countAfterConverge := fm.joinCount()
	select {
	case ips := <-fm.joinCh:
		t.Fatalf("unexpected extra join after peer appeared in Members: %v", ips)
	case <-time.After(150 * time.Millisecond):
	}
	if got := fm.joinCount(); got != countAfterConverge {
		t.Fatalf("join count grew from %d to %d after peer appeared in Members", countAfterConverge, got)
	}
}

func TestPartialJoinRetriesMissingPeers(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	fm := newFakeMemberlist("10.0.0.1")
	fm.setReachable("10.0.0.2", true)
	fm.setReachable("10.0.0.3", false)

	sl := newTestSpeakerList(fm, nil, allIPs, 5*time.Second, 15*time.Millisecond, 50*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	// First join reaches 10.0.0.2 (err == nil, nr == 1 != 2) and must still trigger fast retry for 10.0.0.3.
	sl.Rejoin()
	first := waitForJoin(t, fm.joinCh, time.Second)
	slices.Sort(first)
	if !slices.Equal(first, []string{"10.0.0.2", "10.0.0.3"}) {
		t.Fatalf("first join = %v, want [10.0.0.2 10.0.0.3]", first)
	}

	second := waitForJoin(t, fm.joinCh, time.Second)
	if !slices.Equal(second, []string{"10.0.0.3"}) {
		t.Fatalf("retry join = %v, want [10.0.0.3]", second)
	}

	// Bring 10.0.0.3 back and verify it joins promptly and returns to steady state.
	drainIntCh(fm.membersCh)
	fm.setReachable("10.0.0.3", true)
	waitForMemberCount(t, fm.membersCh, 3)
	drainJoins(fm.joinCh)

	select {
	case ips := <-fm.joinCh:
		t.Fatalf("unexpected join after full cluster recovery: %v", ips)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestRejoinBackoffCapsAndResets(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2"}
	fm := newFakeMemberlist("10.0.0.1")
	fm.setReachable("10.0.0.2", false)

	// Schedule: 25ms -> 50ms -> 100ms -> 200ms -> 200ms (cap), steady-state 400ms.
	sl := newTestSpeakerList(fm, nil, allIPs, 400*time.Millisecond, 25*time.Millisecond, 200*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	sl.Rejoin()
	for range 6 {
		waitForJoin(t, fm.joinCh, time.Second)
	}

	fm.mu.Lock()
	times := slices.Clone(fm.joinTimes)
	fm.mu.Unlock()

	// Intervals: [0->1] ~25ms, [1->2] ~50ms, [2->3] ~100ms, [3->4] ~200ms, [4->5] ~200ms.
	gap1 := times[1].Sub(times[0])
	gap4 := times[4].Sub(times[3])
	gap5 := times[5].Sub(times[4])

	if gap4 <= gap1 {
		t.Fatalf("expected capped backoff gap (%s) to exceed initial gap (%s)", gap4, gap1)
	}
	if gap4 < 140*time.Millisecond || gap5 < 140*time.Millisecond {
		t.Fatalf("backoff did not hold near cap 200ms: gap4=%s gap5=%s", gap4, gap5)
	}
	if gap4 > 600*time.Millisecond || gap5 > 600*time.Millisecond {
		t.Fatalf("backoff exceeded cap unexpectedly: gap4=%s gap5=%s", gap4, gap5)
	}

	// Recover so joinMembers resets backoff and returns to the 400ms steady-state interval.
	// Wait until mlJoin's post-join Members() check observes recovery before dropping the peer.
	drainIntCh(fm.membersCh)
	fm.setReachable("10.0.0.2", true)
	waitForMemberCount(t, fm.membersCh, 2)
	drainJoins(fm.joinCh)

	// Drop the peer without calling Rejoin or NodeLeave; the next steady-state tick
	// will fail and must retry at the reset initial interval (~25ms), not the 200ms cap.
	fm.removeMember("10.0.0.2")
	fm.setReachable("10.0.0.2", false)
	waitForJoin(t, fm.joinCh, 2*time.Second)
	resetStart := time.Now()
	waitForJoin(t, fm.joinCh, time.Second)
	if resetGap := time.Since(resetStart); resetGap >= 140*time.Millisecond {
		t.Fatalf("expected backoff to reset near 25ms after recovery, got %s", resetGap)
	}
}

func TestNodeLeaveResetsLongBackoffWithoutStarvation(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2"}
	fm := newFakeMemberlist("10.0.0.1")
	fm.setReachable("10.0.0.2", false)

	// Start with large max backoff so a NodeLeave reset is clearly observable.
	sl := newTestSpeakerList(fm, nil, allIPs, 10*time.Second, 30*time.Millisecond, 500*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()
	defer func() {
		close(sl.stopCh)
		wg.Wait()
	}()

	// Trigger Rejoin and drive backoff up to the 500ms cap (30 -> 60 -> 120 -> 240 -> 480 -> 500).
	sl.Rejoin()
	for range 6 {
		waitForJoin(t, fm.joinCh, 2*time.Second)
	}

	// Right after the 6th attempt fails, the timer is waiting for 500ms.
	// A NodeLeave must shorten the remaining wait to retryInitialInterval (30ms).
	start := time.Now()
	sl.notifyNodeLeave()
	waitForJoin(t, fm.joinCh, 350*time.Millisecond)
	if elapsed := time.Since(start); elapsed >= 350*time.Millisecond {
		t.Fatalf("NodeLeave did not shorten capped backoff wait: elapsed=%s", elapsed)
	}

	// Repeated cascading NodeLeave events must not starve the pending 30ms timer.
	// Wait until the next attempt finishes, then pulse leaves faster than retryInitialInterval.
	waitForJoin(t, fm.joinCh, time.Second)
	cascadeStart := time.Now()
	donePulsing := make(chan struct{})
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-donePulsing:
				return
			case <-ticker.C:
				sl.notifyNodeLeave()
			}
		}
	}()
	waitForJoin(t, fm.joinCh, 350*time.Millisecond)
	close(donePulsing)
	if elapsed := time.Since(cascadeStart); elapsed >= 350*time.Millisecond {
		t.Fatalf("cascading NodeLeave events starved retry timer: elapsed=%s", elapsed)
	}
}

func TestStopCleanShutdown(t *testing.T) {
	allIPs := []string{"10.0.0.1", "10.0.0.2"}
	fm := newFakeMemberlist("10.0.0.1")
	fm.setReachable("10.0.0.2", false)

	sl := newTestSpeakerList(fm, nil, allIPs, 10*time.Second, 20*time.Millisecond, 80*time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		sl.updateSpeakerIPs()
	}()
	go func() {
		defer wg.Done()
		sl.memberlistWatchEvents()
	}()
	go func() {
		defer wg.Done()
		sl.joinMembers()
	}()

	sl.Rejoin()
	waitForJoin(t, fm.joinCh, time.Second)

	// Calling Stop without closing stopCh must terminate all background goroutines cleanly.
	sl.Stop()
	// Calling Stop a second time must be idempotent and safe.
	sl.Stop()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SpeakerList goroutines to exit after Stop()")
	}

	fm.mu.Lock()
	leaves, shuts := fm.leaveCalls, fm.shutCalls
	fm.mu.Unlock()
	if leaves != 1 || shuts != 1 {
		t.Fatalf("expected Leave and Shutdown to be invoked once across repeated Stop calls, got leave=%d shutdown=%d", leaves, shuts)
	}
}

func TestNewAndStopRealMemberlist(t *testing.T) {
	stopCh := make(chan struct{})
	sl, err := New(log.NewNopLogger(), "test-node", "127.0.0.1", "0", "test-secret", "metallb-system", "app=metallb", false, stopCh)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	usable := sl.UsableSpeakers()
	if usable.Disabled || !usable.Nodes["test-node"] {
		t.Fatalf("unexpected UsableSpeakers(): %+v", usable)
	}
	close(stopCh)

	// Repeated Stop calls on a real memberlist must not panic.
	sl.Stop()
	sl.Stop()
}
