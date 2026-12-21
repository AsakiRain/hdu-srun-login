package srun

import (
	"context"
	"maps"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsNetworkEvents(t *testing.T) {
	if unsafe.Offsetof(ipInterfaceKey{}.Index) != 16 || unsafe.Offsetof(unicastKey{}.Index) != 40 {
		t.Fatal("incorrect native callback offsets")
	}
	for _, tc := range []struct {
		event windowsChange
		want  string
	}{
		{windowsChange{source: "interface", index: 6, family: windows.AF_INET, kind: windows.MibParameterNotification}, "Windows interface index=6 family=IPv4 type=parameter"},
		{windowsChange{source: "unicast", index: 7, family: windows.AF_INET6, kind: windows.MibDeleteInstance}, "Windows unicast index=7 family=IPv6 type=deleted"},
	} {
		if got := tc.event.reason(); got != tc.want {
			t.Fatalf("got %q", got)
		}
	}
}

func TestAdapterDiff(t *testing.T) {
	old := adapterSnapshot{6: {"name": "WLAN", "link": "up", "IPv4": "10.0.0.2/24", "metric4": "20"}}
	next := adapterSnapshot{6: {"name": "WLAN", "link": "down", "IPv4": "10.0.0.2/24", "metric4": "50"}}
	got := describeAdapterChange(old, next, 6)
	if got != `interface="WLAN" link="up"->"down" metric4="20"->"50"` {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		a, b adapterSnapshot
		want string
	}{
		{nil, next, "no previous snapshot"}, {old, old, "no tracked field changed"}, {old, adapterSnapshot{}, "disappeared"}, {adapterSnapshot{}, next, "appeared"},
	} {
		if got := describeAdapterChange(tc.a, tc.b, 6); !strings.Contains(got, tc.want) {
			t.Fatal(got)
		}
	}
}

func TestReadWindowsAdapters(t *testing.T) {
	snapshot, err := readAdapters()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot) == 0 {
		t.Fatal("missing loopback adapter")
	}
	for index, state := range snapshot {
		if state["link"] == "up" && state["IPv4"] != "" {
			t.Logf("index=%d level=%q", index, state["connectivity"])
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := watchNetworkChanges(ctx, make(chan string, 1), NewNetworkWatcher(nil)); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsProbeFilter(t *testing.T) {
	base := adapterState{"name": "WLAN", "link": "up", "IPv4": "10.0.0.1/24", "gateway4": "10.0.0.254", "connectivity": "internet"}
	for _, tc := range []struct {
		key, value string
		accept     bool
	}{
		{"signal", "55", false}, {"speed", "866", false}, {"metric6", "70", false}, {"metric4", "10", false},
		{"IPv6", "2001:db8::4", false}, {"MTU", "1492", false}, {"DNS", "10.0.0.2", false},
		{"link", "up", false}, {"link", "down", true}, {"IPv4", "10.0.0.2/24", true}, {"IPv4", "", true},
		{"gateway4", "10.0.0.3", true}, {"connectivity", "local", true}, {"connectivity", "constrained", true},
	} {
		next := maps.Clone(base)
		next[tc.key] = tc.value
		got := windowsProbeReason(base, next, InterfacePolicy{})
		if (got != "") != tc.accept {
			t.Errorf("%s=%s: %q", tc.key, tc.value, got)
		}
		if windowsProbeReason(base, next, InterfacePolicy{Mode: "manual", Names: []string{"ETH"}}) != "" {
			t.Error("manual policy accepted excluded interface")
		}
	}
	local := maps.Clone(base)
	local["connectivity"] = "local"
	if windowsProbeReason(local, base, InterfacePolicy{}) != "" {
		t.Error("internet recovery caused a redundant check")
	}
	if windowsProbeReason(nil, base, InterfacePolicy{}) == "" || windowsProbeReason(base, nil, InterfacePolicy{}) == "" {
		t.Error("missed IPv4 interface addition or removal")
	}
}
