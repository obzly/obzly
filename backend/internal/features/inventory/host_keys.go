package inventory

import (
	"slices"
	"strings"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
)

// attributeHostNameShared marks a host (and its Docker containers) whose
// name another machine has too, so charts, logs and alerts also go by its
// host_id.
const attributeHostNameShared = "host_name_shared"

// hostSpan is when one machine (host_id) of a host name reported.
type hostSpan struct {
	id, platform string
	first, last  time.Time
}

// findSharedHosts gives machines that share a host name keys of their own.
// A host's key is its name; only when two host_ids report under one name
// at the same time does one keep the name's key (the stored host's, else
// the oldest) and the others get <name>/<host_id>, kept from then on. One
// machine taking over from another stays the same host.
func (o *observation) findSharedHosts(series []metrics_core.SeriesLifetimeDTO) {
	byName := map[string][]*hostSpan{}
	for _, s := range series {
		l := s.Labels
		name, id := l["host_name"], l["host_id"]
		if name == "" || id == "" || o.nodeHosts[name] || l["k8s_pod_name"] != "" ||
			(s.MetricName != "system_memory_usage" && s.MetricName != "container_memory_usage_total") {
			continue
		}
		i := slices.IndexFunc(byName[name], func(h *hostSpan) bool { return h.id == id })
		if i < 0 {
			byName[name] = append(byName[name], &hostSpan{id, l["cloud_platform"], s.FirstSeen, s.LastSeen})
			continue
		}
		span := byName[name][i]
		if s.FirstSeen.Before(span.first) {
			span.first = s.FirstSeen
		}
		span.last = latest(span.last, s.LastSeen)
	}
	for name, spans := range byName {
		var unkeyed []*hostSpan
		for _, span := range spans {
			if o.stored[sharedHostKey(name, span.id)] != nil {
				o.ownHostKey(name, span.id)
			} else {
				unkeyed = append(unkeyed, span)
			}
		}
		owner := ""
		if stored := o.stored[hostKey(name)]; stored != nil {
			owner = stored.Attributes["host_id"]
		}
		if !slices.ContainsFunc(unkeyed, func(h *hostSpan) bool { return h.id == owner }) && len(unkeyed) > 0 {
			owner = slices.MinFunc(unkeyed, func(a, b *hostSpan) int {
				if c := a.first.Compare(b.first); c != 0 {
					return c
				}
				return strings.Compare(a.id, b.id)
			}).id
		}
		for _, span := range unkeyed {
			if span.id != owner && slices.ContainsFunc(spans, span.reportsBeside) {
				o.ownHostKey(name, span.id)
			}
		}
	}
}

func (o *observation) ownHostKey(name, id string) {
	o.hostKeys[name+"\x00"+id] = sharedHostKey(name, id)
	o.sharedNames[name] = true
}

// hostKeyOf is the key of the host a series is from.
func (o *observation) hostKeyOf(l map[string]string) string {
	if key, ok := o.hostKeys[l["host_name"]+"\x00"+l["host_id"]]; ok {
		return key
	}
	return hostKey(l["host_name"])
}

// dockerKeyOf is the key of a Docker container a series is from.
func (o *observation) dockerKeyOf(l map[string]string, name string) string {
	return dockerKey(strings.TrimPrefix(o.hostKeyOf(l), hostKey("")), name)
}

func (o *observation) markSharedName(a *Asset) {
	if o.sharedNames[a.Node] {
		a.Attributes[attributeHostNameShared] = "true"
	}
}

// reportsBeside: another machine reported under the same name at the same
// time. An agent that knows the cloud and one that doesn't may well run on
// one machine, so those two don't count.
func (h *hostSpan) reportsBeside(other *hostSpan) bool {
	if h.id == other.id || h.platform != other.platform {
		return false
	}
	start, end := latest(h.first, other.first), h.last
	if other.last.Before(end) {
		end = other.last
	}
	return end.Sub(start) > notReportingAfter
}

func sharedHostKey(name, id string) string { return hostKey(name) + "/" + id }
