package srun

import (
	"fmt"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type adapterState map[string]string
type adapterSnapshot map[uint32]adapterState

var getConnectivityHint = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetNetworkConnectivityHintForInterface")

func connectivityLevel(index uint32) string {
	if getConnectivityHint.Find() != nil {
		return ""
	}
	// NL_NETWORK_CONNECTIVITY_HINT: two enums followed by three BOOLEANs.
	var hint struct {
		level, cost                          uint32
		approachingLimit, overLimit, roaming byte
	}
	code, _, _ := getConnectivityHint.Call(uintptr(index), uintptr(unsafe.Pointer(&hint)))
	levels := [...]string{"unknown", "none", "local", "internet", "constrained", "hidden"}
	if code != 0 || hint.level >= uint32(len(levels)) {
		return ""
	}
	return levels[hint.level]
}

func readAdapters() (adapterSnapshot, error) {
	size := uint32(15000)
	for {
		buf := make([]byte, size)
		head := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_INCLUDE_GATEWAYS|windows.GAA_FLAG_INCLUDE_ALL_INTERFACES, 0, head, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW && size > uint32(len(buf)) {
			continue
		}
		if err == windows.ERROR_NO_DATA || (err == nil && size == 0) {
			return adapterSnapshot{}, nil
		}
		if err != nil {
			return nil, err
		}
		snapshot := adapterSnapshot{}
		for a := head; a != nil; a = a.Next {
			state := adapterFields(a)
			if a.IfIndex != 0 {
				snapshot[a.IfIndex] = state
			}
			if a.IfIndex == 0 && a.Ipv6IfIndex != 0 {
				snapshot[a.Ipv6IfIndex] = state
			}
		}
		return snapshot, nil
	}
}

func adapterFields(a *windows.IpAdapterAddresses) adapterState {
	status := fmt.Sprint(a.OperStatus)
	switch a.OperStatus {
	case windows.IfOperStatusUp:
		status = "up"
	case windows.IfOperStatusDown:
		status = "down"
	case windows.IfOperStatusDormant:
		status = "dormant"
	case windows.IfOperStatusLowerLayerDown:
		status = "lower-layer-down"
	}
	var ipv4, ipv6, gateways, gateways4, dns []string
	for u := a.FirstUnicastAddress; u != nil; u = u.Next {
		ip := u.Address.IP()
		if ip == nil {
			continue
		}
		s := fmt.Sprintf("%s/%d", ip, u.OnLinkPrefixLength)
		if ip.To4() != nil {
			if ip.IsGlobalUnicast() {
				ipv4 = append(ipv4, s)
			}
		} else {
			ipv6 = append(ipv6, s)
		}
	}
	for g := a.FirstGatewayAddress; g != nil; g = g.Next {
		ip := g.Address.IP()
		gateways = append(gateways, ip.String())
		if ip.To4() != nil {
			gateways4 = append(gateways4, ip.String())
		}
	}
	for d := a.FirstDnsServerAddress; d != nil; d = d.Next {
		dns = append(dns, d.Address.IP().String())
	}
	sort.Strings(ipv4)
	sort.Strings(ipv6)
	sort.Strings(gateways)
	sort.Strings(gateways4)
	var level string
	if status == "up" && len(ipv4) > 0 {
		level = connectivityLevel(a.IfIndex)
	}
	return adapterState{
		"connectivity": level, "gateway4": strings.Join(gateways4, ","),
		"name": windows.UTF16PtrToString(a.FriendlyName), "link": status,
		"MTU": fmt.Sprint(a.Mtu), "metric4": fmt.Sprint(a.Ipv4Metric), "metric6": fmt.Sprint(a.Ipv6Metric),
		"IPv4": strings.Join(ipv4, ","), "IPv6": strings.Join(ipv6, ","),
		"gateway": strings.Join(gateways, ","), "DNS": strings.Join(dns, ","),
	}
}

func describeAdapterChange(prev, next adapterSnapshot, index uint32) string {
	old, now := prev[index], next[index]
	name := now["name"]
	if name == "" {
		name = old["name"]
	}
	prefix := fmt.Sprintf("interface=%q ", name)
	switch {
	case prev == nil:
		return prefix + "no previous snapshot"
	case old == nil && now == nil:
		return prefix + "interface absent in both snapshots"
	case old == nil:
		return prefix + "interface appeared"
	case now == nil:
		return prefix + "interface disappeared"
	}
	var diff []string
	for key, value := range now {
		if old[key] != value {
			diff = append(diff, fmt.Sprintf("%s=%q->%q", key, old[key], value))
		}
	}
	if len(diff) == 0 {
		return prefix + "no tracked field changed between snapshots"
	}
	sort.Strings(diff)
	return prefix + strings.Join(diff, " ")
}
