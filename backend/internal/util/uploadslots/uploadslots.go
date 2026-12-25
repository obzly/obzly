// Package uploadslots bounds the request bodies of anonymous senders: how many are held
// at once, and how slowly one may arrive.
package uploadslots

import (
	"net/netip"
	"sync"
	"time"
)

// cutAfter is how long an upload is safe when all of its group's places are taken. A
// visitor's body arrives in milliseconds.
const cutAfter = time.Second

// Limits are the bodies in memory at once: Total in all, and PerAddress.
type Limits struct {
	Total, PerAddress int
	// PerGroup is how many of a group (a Site or a web app) are read at once, and
	// PerGroupHeld how many it has with those that have arrived; 0 is the same number.
	PerGroup, PerGroupHeld int
}

// Slots counts the bodies in memory. Its maps hold only what is there now.
type Slots struct {
	limits Limits

	mu        sync.Mutex
	total     int
	groups    map[string]*group
	byAddress map[netip.Prefix]int
}

type group struct {
	held    int
	reading map[*Place]struct{} // of those held
}

// Place is one body's place, until Release.
type Place struct {
	slots   *Slots
	group   string
	address netip.Prefix
	body    *Body
	since   time.Time

	counted, released bool // under slots.mu
}

func New(limits Limits) *Slots {
	if limits.PerGroupHeld == 0 {
		limits.PerGroupHeld = limits.PerGroup
	}
	return &Slots{limits: limits, groups: map[string]*group{}, byAddress: map[netip.Prefix]int{}}
}

// Take takes a place, or says which limit is reached: "address_uploads" or
// "uploads_full". A zero address has no limit of its own.
//
// In a full group, an address without a place gets that of the oldest body that has been
// read for over cutAfter. Whoever holds places can't do that, or many slow senders would
// take turns and still keep everyone else out. A nil body is never cut off.
func (s *Slots) Take(groupName string, address netip.Prefix, body *Body) (place *Place, refused string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[groupName]
	if g == nil {
		g = &group{reading: map[*Place]struct{}{}}
	}
	perAddress := s.limits.PerAddress
	if s.total > s.limits.Total/2 || len(g.reading) > s.limits.PerGroup/2 || g.held > s.limits.PerGroupHeld/2 {
		// The rest is for many addresses: a few can't fill it.
		perAddress = max(1, perAddress/4)
	}
	full := len(g.reading) >= s.limits.PerGroup || g.held >= s.limits.PerGroupHeld
	switch {
	case s.total >= s.limits.Total, full && (s.byAddress[address] > 0 || !s.cutOldest(g)):
		return nil, "uploads_full"
	case address.IsValid() && s.byAddress[address] >= perAddress:
		return nil, "address_uploads"
	}
	place = &Place{slots: s, group: groupName, address: address, body: body, since: time.Now(), counted: true}
	s.total++
	s.groups[groupName] = g
	g.held++
	g.reading[place] = struct{}{}
	if address.IsValid() {
		s.byAddress[address]++
	}
	return place, ""
}

// cutOldest makes room in g. The one cut off still counts in all until its Release, as
// its memory is in use until then.
func (s *Slots) cutOldest(g *group) bool {
	var oldest *Place
	for place := range g.reading {
		if place.body != nil && (oldest == nil || place.since.Before(oldest.since)) {
			oldest = place
		}
	}
	if oldest == nil || time.Since(oldest.since) < cutAfter || !oldest.body.cutOff() {
		return false
	}
	s.uncount(oldest)
	return true
}

// Arrived ends the reading: what follows no longer takes the place of a body that is
// still on its way.
func (p *Place) Arrived() {
	p.slots.mu.Lock()
	defer p.slots.mu.Unlock()
	if p.counted {
		delete(p.slots.groups[p.group].reading, p)
	}
}

// Release gives the place back; again, it does nothing.
func (p *Place) Release() {
	s := p.slots
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	s.total--
	s.uncount(p)
}

// uncount takes place, once, from its group's and its address's.
func (s *Slots) uncount(place *Place) {
	if !place.counted {
		return
	}
	place.counted = false
	g := s.groups[place.group]
	delete(g.reading, place)
	if g.held--; g.held == 0 {
		delete(s.groups, place.group)
	}
	if !place.address.IsValid() {
		return
	}
	if s.byAddress[place.address]--; s.byAddress[place.address] == 0 {
		delete(s.byAddress, place.address)
	}
}

// InUse is how many places are taken.
func (s *Slots) InUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}
