package srun

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Copy only the identifying fields. Native NET_LUID is aligned to 8 bytes
// even on 32-bit Windows. SOCKADDR_INET occupies 28 bytes before padding.
type ipInterfaceKey struct {
	Family uint16
	_      [6]byte
	Luid   uint64
	Index  uint32
}
type unicastKey struct {
	Family uint16
	_      [30]byte
	Luid   uint64
	Index  uint32
}

type windowsChange struct {
	at     time.Time
	source string
	kind   uint32
	family uint16
	index  uint32
}

func (e windowsChange) reason() string {
	family := fmt.Sprintf("AF_%d", e.family)
	switch e.family {
	case windows.AF_INET:
		family = "IPv4"
	case windows.AF_INET6:
		family = "IPv6"
	}
	kind := fmt.Sprintf("unknown(%d)", e.kind)
	switch e.kind {
	case windows.MibParameterNotification:
		kind = "parameter"
	case windows.MibAddInstance:
		kind = "added"
	case windows.MibDeleteInstance:
		kind = "deleted"
	}
	return fmt.Sprintf("Windows %s index=%d family=%s type=%s", e.source, e.index, family, kind)
}

func watchNetworkChanges(ctx context.Context, events chan<- string, w *NetworkWatcher) error {
	// Never retain OS pointers or perform network queries on the callback thread.
	changes := make(chan windowsChange, 128)
	var dropped atomic.Uint32
	enqueue := func(e windowsChange) {
		if e.kind == windows.MibInitialNotification {
			return
		}
		e.at = time.Now()

		select {
		case changes <- e:
		default:
			dropped.Add(1)
		}
	}
	callback := windows.NewCallback(func(_ unsafe.Pointer, row *ipInterfaceKey, kind uint32) uintptr {
		if row != nil {
			enqueue(windowsChange{source: "interface", kind: kind, family: row.Family, index: row.Index})
		}
		return 0
	})
	addressCallback := windows.NewCallback(func(_ unsafe.Pointer, row *unicastKey, kind uint32) uintptr {
		if row != nil {
			enqueue(windowsChange{source: "unicast", kind: kind, family: row.Family, index: row.Index})
		}
		return 0
	})
	previous, err := readAdapters()
	if err != nil {
		w.logger.Logf("WARNING", "Windows network baseline unavailable: %v", err)
	}
	var handle, addrHandle windows.Handle
	if err := windows.NotifyIpInterfaceChange(windows.AF_UNSPEC, callback, nil, false, &handle); err != nil {
		w.logger.Logf("WARNING", "Interface notifications unavailable: %v; polling continues", err)
	} else {
		defer windows.CancelMibChangeNotify2(handle)
	}
	addrErr := windows.NotifyUnicastIpAddressChange(windows.AF_UNSPEC, addressCallback, nil, false, &addrHandle)
	if addrErr != nil {
		w.logger.Logf("WARNING", "Windows unicast diagnostics unavailable: %v", addrErr)
	} else {
		defer windows.CancelMibChangeNotify2(addrHandle)
	}
	w.logger.Logf("INFO", "Windows network watcher started: interfaces=%d unicast=%t connectivity_api=%t", len(previous), addrErr == nil, getConnectivityHint.Find() == nil)
	for index, state := range previous {
		if state["connectivity"] != "" {
			w.logger.Logf("INFO", "Network baseline interface=%q index=%d connectivity=%s", state["name"], index, state["connectivity"])
		}
	}
	interval := w.PollInterval
	if interval <= 0 {
		interval = DefaultNetworkPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		var e windowsChange
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case e = <-changes:
		}
		if n := dropped.Swap(0); n != 0 {
			w.logger.Logf("WARNING", "Skipped %d Windows network notifications (queue full)", n)
		}
		current, err := readAdapters()
		if err != nil {
			w.logger.Logf("WARNING", "Windows network snapshot failed: %v", err)
			continue
		}
		if previous != nil {
			for _, idx := range adapterIndices(previous, current) {
				before, after := previous[idx], current[idx]
				reason := windowsProbeReason(before, after, w.Policy)
				if reason == "" && e.index != idx && before["connectivity"] == after["connectivity"] {
					continue
				}
				var source string
				if e.index == idx {
					source = e.reason() + " at=" + e.at.Format("15:04:05.000")
				} else {
					source = fmt.Sprintf("Windows snapshot index=%d", idx)
				}
				decision := "ignored"
				if reason != "" {
					decision = "accepted: " + reason
					emitNetworkEvent(ctx, events, fmt.Sprintf("Windows index=%d %s", idx, reason))
				}
				w.logger.Logf("INFO", "%s %s decision=%s", source, describeAdapterChange(previous, current, idx), decision)
			}
		}
		previous = current
	}
}

func adapterIndices(prev, next adapterSnapshot) []uint32 {
	indices := make([]uint32, 0, len(next))
	for idx := range prev {
		indices = append(indices, idx)
	}
	for idx := range next {
		if prev[idx] == nil {
			indices = append(indices, idx)
		}
	}
	return indices
}

// A notification is only a prompt to read state. The same allowlist applies
// to polls so an ignored notification cannot trigger a second check later.
func windowsProbeReason(before, after adapterState, policy InterfacePolicy) string {
	usable := func(state adapterState) bool {
		return state["link"] == "up" && state["IPv4"] != "" &&
			(policy.EffectiveMode() != "manual" || slices.Contains(policy.Names, state["name"]))
	}
	was, now := usable(before), usable(after)
	switch {
	case was != now:
		return "IPv4 interface availability changed"
	case !now:
		return ""
	case before["IPv4"] != after["IPv4"]:
		return "IPv4 address or prefix changed"
	case before["gateway4"] != after["gateway4"]:
		return "IPv4 gateway changed"
	case before["connectivity"] != "" && before["connectivity"] != after["connectivity"] && (after["connectivity"] == "local" || after["connectivity"] == "constrained"):
		return "local or constrained connectivity"
	default:
		return ""
	}
}
