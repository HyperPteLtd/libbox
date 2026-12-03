package loadbalance

import (
	"context"
	"slices"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/protocol/group"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service/pause"
)

type member struct {
	index    int
	tag      string
	outbound adapter.Outbound
	hash     uint64
	conns    *interrupt.Group

	// Guarded by Group.access.
	healthy bool
	// suspect is when a dial through this healthy member last failed, or zero.
	// New dials avoid a suspected member, but it stays healthy until a check
	// that starts after the failure settles it.
	suspect   time.Time
	successes int
	measured  bool
	delay     uint16
}

// view is the immutable routing state that dials read without locking. A new
// view is published after every change to member state. Eligibility excludes
// suspected members; health reports them as healthy.
type view struct {
	eligibleTCP []bool
	eligibleUDP []bool
	fallback    bool
	selected    string
	delay       int
	health      Health
}

// publish must be called with access held.
func (g *Group) publish() *view {
	v := &view{delay: -1, health: Health{Group: g.Tag(), Healthy: []string{}, Unhealthy: []string{}}}
	for _, m := range g.members {
		if !m.healthy {
			v.health.Unhealthy = append(v.health.Unhealthy, m.tag)
			continue
		}
		v.health.Healthy = append(v.health.Healthy, m.tag)
		if m.measured && (v.delay < 0 || int(m.delay) < v.delay) {
			v.delay, v.selected = int(m.delay), m.tag
		}
	}
	v.eligibleTCP = g.eligibleMembers(N.NetworkTCP)
	v.eligibleUDP = g.eligibleMembers(N.NetworkUDP)
	switch {
	case len(v.health.Healthy) == 0 && g.fallback != nil:
		v.fallback, v.selected = true, g.fallbackTag
		v.health.Fallback = g.fallbackTag
	case v.selected == "" && len(v.health.Healthy) > 0:
		v.selected = v.health.Healthy[0]
	case v.selected == "":
		v.selected = g.tags[0]
	}
	g.view.Store(v)
	return v
}

// Called with access held. Only members that support this network may set its
// latency threshold; a fast TCP-only proxy cannot disqualify working UDP peers.
func (g *Group) eligibleMembers(network string) []bool {
	eligible := make([]bool, len(g.members))
	minimum := -1
	for _, m := range g.members {
		eligible[m.index] = m.healthy && m.suspect.IsZero() && supportsNetwork(m.outbound, network)
		if eligible[m.index] && m.measured && (minimum < 0 || int(m.delay) < minimum) {
			minimum = int(m.delay)
		}
	}
	for _, m := range g.members {
		eligible[m.index] = eligible[m.index] && (g.tolerance == 0 || minimum < 0 || !m.measured || int(m.delay) <= minimum+g.tolerance)
	}
	return eligible
}

// apply records one completed check round that started at started. The first
// round reports the group's health even when nothing changed, so a host sees
// every new runtime's state.
//
// A member that fails a check leaves at once. A failed member rejoins after
// recoveryChecks consecutive successful rounds, so a flapping member does not
// move sites back and forth. The first success is enough after a network
// change, which makes earlier failures moot, and while the group has neither a
// healthy member nor a fallback: its sites then dial the failed members in
// site order anyway, so the rejoin moves no site and only stops reporting a
// working group as down.
//
// A round that started after a dial failure settles the suspicion it raised:
// the member stays if it passes and leaves if it fails.
func (g *Group) apply(results map[string]uint16, fresh bool, started time.Time) {
	var failed []*member
	g.access.Lock()
	if g.closed {
		g.access.Unlock()
		return
	}
	previous := g.view.Load()
	immediate := fresh || (g.fallback == nil && len(previous.health.Healthy) == 0)
	changed := !g.reported
	for _, m := range g.members {
		if !m.suspect.IsZero() && !m.suspect.After(started) {
			m.suspect = time.Time{}
		}
		delay, ok := results[m.tag]
		if !ok {
			m.measured, m.successes = false, 0
			if m.healthy {
				m.healthy, m.suspect, changed = false, time.Time{}, true
				failed = append(failed, m)
				g.logger.Warn("outbound ", m.tag, " failed its health check")
			}
			continue
		}
		m.measured, m.delay = true, delay
		if m.healthy {
			continue
		}
		m.successes++
		if immediate || m.successes >= g.recoveryChecks {
			m.healthy, m.successes, changed = true, 0, true
			g.logger.Info("outbound ", m.tag, " recovered")
		}
	}
	current := g.publish()
	if changed {
		g.notify(previous, current)
	}
	g.access.Unlock()
	g.settle(previous, current, failed)
}

// fail stops new dials from choosing a member right after a dial through it
// failed, and starts a check round to settle it. One failed dial is weak
// evidence: the destination or a brief network outage may be at fault. So the
// member stays healthy and keeps its connections until the check fails it.
func (g *Group) fail(m *member, err error) {
	g.access.Lock()
	if g.closed || !m.healthy || !m.suspect.IsZero() {
		g.access.Unlock()
		return
	}
	m.suspect = time.Now()
	g.logger.Warn("outbound ", m.tag, " failed, checking it: ", err)
	g.publish()
	g.access.Unlock()
	g.request()
}

// confirm records that a URL test just reached its target through m. Like a
// check after a network change, that is fresh evidence the member works, so a
// failed member rejoins at once and a suspicion ends.
func (g *Group) confirm(m *member, delay uint16) {
	g.access.Lock()
	if g.closed {
		g.access.Unlock()
		return
	}
	changed := !m.healthy
	if changed {
		g.logger.Info("outbound ", m.tag, " recovered: a URL test through it succeeded")
	}
	m.healthy, m.suspect, m.successes = true, time.Time{}, 0
	m.measured, m.delay = true, delay
	previous := g.view.Load()
	current := g.publish()
	if changed {
		g.notify(previous, current)
	}
	g.access.Unlock()
	if _, isGroup := m.outbound.(adapter.OutboundGroup); !isGroup {
		g.history.StoreURLTestHistory(m.tag, &adapter.URLTestHistory{Time: time.Now(), Delay: delay})
	}
	g.settle(previous, current, nil)
}

// Confirm records that a URL test through the member tagged tag just
// succeeded. It does nothing when tag is not a member.
func (g *Group) Confirm(tag string, delay uint16) {
	if g.view.Load() == nil {
		return
	}
	for _, m := range g.members {
		if m.tag == tag {
			g.confirm(m, delay)
		}
	}
}

// Health returns the group's current health, the snapshot that the latest
// observer call carried or would carry. It is false before the group starts.
func (g *Group) Health() (Health, bool) {
	v := g.view.Load()
	if v == nil {
		return Health{}, false
	}
	health := v.health
	health.Healthy, health.Unhealthy = slices.Clone(health.Healthy), slices.Clone(health.Unhealthy)
	return health, true
}

// refreshDelays adopts delays measured elsewhere, such as a host URL test of
// a member, without changing health.
func (g *Group) refreshDelays() {
	g.access.Lock()
	if g.closed || g.view.Load() == nil {
		g.access.Unlock()
		return
	}
	for _, m := range g.members {
		if history := g.history.LoadURLTestHistory(group.RealTag(m.outbound, N.NetworkTCP)); history != nil && m.healthy {
			m.measured, m.delay = true, history.Delay
		}
	}
	previous := g.view.Load()
	current := g.publish()
	g.access.Unlock()
	g.settle(previous, current, nil)
}

// notify must be called with access held so observers see changes in order.
func (g *Group) notify(previous, current *view) {
	if previous != nil && previous.fallback != current.fallback {
		if current.fallback {
			g.logger.Warn("no healthy outbound, using fallback ", g.fallbackTag)
		} else {
			g.logger.Info("healthy outbound available, leaving fallback ", g.fallbackTag)
		}
	}
	g.reported = true
	if g.observer != nil {
		g.observer(current.health)
	}
}

// settle applies the side effects of a published view outside the lock.
func (g *Group) settle(previous, current *view, failed []*member) {
	for _, m := range failed {
		m.conns.Interrupt(g.interruptExternal)
	}
	if previous != nil && previous.fallback && !current.fallback {
		g.fallbackConns.Interrupt(g.interruptExternal)
	}
	// The group's own history entry is the delay of its representative member.
	// A parent urltest group reads it through RealTag; a group that has no
	// healthy member reports none. Concurrent changes may settle out of order,
	// so write the latest view rather than this one.
	if latest := g.view.Load(); latest.delay >= 0 {
		g.history.StoreURLTestHistory(g.Tag(), &adapter.URLTestHistory{Time: time.Now(), Delay: uint16(latest.delay)})
	} else if g.history.LoadURLTestHistory(g.Tag()) != nil {
		g.history.DeleteURLTestHistory(g.Tag())
	}
}

func (g *Group) probe(ctx context.Context, fresh bool) map[string]uint16 {
	started := time.Now()
	outbounds := make([]adapter.Outbound, len(g.members))
	for i, m := range g.members {
		outbounds[i] = m.outbound
		if _, isGroup := m.outbound.(adapter.OutboundGroup); isGroup {
			outbounds[i] = probeOutbound{m.outbound}
		}
	}
	// The upstream helper flattens groups and then reads their shared history.
	// Probe a group through its actual dialer, including its fallback path, and
	// isolate this round's measurements from each child's representative delay.
	history := urltest.NewHistoryStorage()
	defer history.Close()
	results := group.URLTestOutbounds(ctx, g.manager, history, g.logger, outbounds, g.link, g.interval, true)
	if ctx.Err() == nil {
		for _, m := range g.members {
			if _, isGroup := m.outbound.(adapter.OutboundGroup); isGroup {
				continue
			}
			if delay, ok := results[m.tag]; ok {
				g.history.StoreURLTestHistory(m.tag, &adapter.URLTestHistory{Time: time.Now(), Delay: delay})
			} else {
				g.history.DeleteURLTestHistory(m.tag)
			}
		}
		g.apply(results, fresh, started)
	}
	return results
}

// Expose only the transport methods, so URLTestOutbounds measures the group
// instead of recursively inspecting All/Selected and trusting cached history.
type probeOutbound struct{ adapter.Outbound }

// run checks all members once, then every interval while the group carries
// traffic, plus whenever a dial fails or the network changes.
func (g *Group) run(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	g.cancel, g.done = cancel, make(chan struct{})
	go g.loop(ctx)
}

func (g *Group) loop(ctx context.Context) {
	defer close(g.done)
	ticker := time.NewTicker(g.interval)
	defer ticker.Stop()
	if g.pause != nil {
		callback := pause.RegisterTicker(g.pause, ticker, g.interval, nil)
		defer g.pause.UnregisterCallback(callback)
	}
	if !g.paused() {
		g.probe(ctx, false)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.wake:
		case <-ticker.C:
			if g.idle() {
				continue
			}
		}
		if !g.paused() {
			g.probe(ctx, g.fresh.Swap(false))
		}
	}
}

func (g *Group) request() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// touch records traffic. Checks pause after idle_timeout without traffic, so
// the first connection after that refreshes member health.
func (g *Group) touch() {
	now := time.Now().UnixNano()
	if time.Duration(now-g.lastActive.Swap(now)) > g.idleTimeout {
		g.request()
	}
}

func (g *Group) idle() bool {
	return time.Since(time.Unix(0, g.lastActive.Load())) > g.idleTimeout
}

func (g *Group) paused() bool {
	return g.pause != nil && (g.pause.IsDevicePaused() || g.pause.IsNetworkPaused())
}
