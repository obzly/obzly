package control_plane_services

import (
	"net/netip"
	"slices"
	"sync"
	"time"
)

// How many requests are forwarded to one Site at once. They apply with a web app's rate
// limits off too: whoever turns those off must not take the Site from other projects.
const (
	rumMaxInFlightPerSite    = 32
	rumMaxInFlightPerApp     = 16
	rumMaxInFlightPerAddress = 8
	// rumPlaceWait evens out many visitors sending at the same moment: a page that is
	// closing can't try again.
	rumPlaceWait = 500 * time.Millisecond
)

// rumPlaces is a Site's forwarding places. Those who wait are bounded by the upload
// places they still hold.
type rumPlaces struct {
	mu        sync.Mutex
	total     int
	byApp     map[string]int
	byAddress map[netip.Prefix]int
	waiting   []*rumWaiter // the longest waiting first
}

type rumWaiter struct {
	app     string
	address netip.Prefix
	granted chan struct{}
}

func newRumPlaces() *rumPlaces {
	return &rumPlaces{byApp: map[string]int{}, byAddress: map[netip.Prefix]int{}}
}

// take waits up to rumPlaceWait for a place, given back with give.
func (p *rumPlaces) take(app string, address netip.Prefix) bool {
	p.mu.Lock()
	if p.grant(app, address) {
		p.mu.Unlock()
		return true
	}
	waiter := &rumWaiter{app: app, address: address, granted: make(chan struct{})}
	p.waiting = append(p.waiting, waiter)
	p.mu.Unlock()

	timer := time.NewTimer(rumPlaceWait)
	defer timer.Stop()
	select {
	case <-waiter.granted:
		return true
	case <-timer.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.waiting, waiter)
	if i < 0 {
		return true // granted just now
	}
	p.waiting = slices.Delete(p.waiting, i, i+1)
	return false
}

// give hands the place to those who waited longest and may have it.
func (p *rumPlaces) give(app string, address netip.Prefix) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total--
	if p.byApp[app]--; p.byApp[app] == 0 {
		delete(p.byApp, app)
	}
	if address.IsValid() {
		if p.byAddress[address]--; p.byAddress[address] == 0 {
			delete(p.byAddress, address)
		}
	}
	p.waiting = slices.DeleteFunc(p.waiting, func(waiter *rumWaiter) bool {
		granted := p.grant(waiter.app, waiter.address)
		if granted {
			close(waiter.granted)
		}
		return granted
	})
}

func (p *rumPlaces) grant(app string, address netip.Prefix) bool {
	if p.total >= rumMaxInFlightPerSite || p.byApp[app] >= rumMaxInFlightPerApp ||
		p.byAddress[address] >= rumMaxInFlightPerAddress {
		return false
	}
	p.total++
	p.byApp[app]++
	if address.IsValid() {
		p.byAddress[address]++
	}
	return true
}
