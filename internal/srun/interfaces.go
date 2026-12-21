package srun

import (
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"sort"
	"strings"
	"syscall"
)

type InterfacePolicy struct {
	Mode  string
	Names []string
}

// Preserve the behavior of configuration files predating interface_mode.
func (p InterfacePolicy) EffectiveMode() string {
	if p.Mode != "" {
		return p.Mode
	}
	if len(p.Names) > 0 {
		return "manual"
	}
	return "system"
}

func (p InterfacePolicy) Validate() error {
	switch p.EffectiveMode() {
	case "system", "auto":
	case "manual":
		if len(p.Names) == 0 {
			return fmt.Errorf("manual mode requires bind_interfaces")
		}
		for _, name := range p.Names {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("bind_interfaces contains an empty name")
			}
		}
	default:
		return fmt.Errorf("interface_mode must be system, auto or manual")
	}
	return nil
}

type binding struct {
	name  string
	index int
	ip    net.IP
}

func (p InterfacePolicy) bindings(log Logger) ([]binding, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if p.EffectiveMode() == "system" {
		return []binding{{name: "system"}}, nil
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	sort.Slice(interfaces, func(i, j int) bool { return interfaces[i].Index < interfaces[j].Index })
	if p.EffectiveMode() == "manual" {
		byName := make(map[string]net.Interface)
		for _, iface := range interfaces {
			byName[iface.Name] = iface
		}
		interfaces = nil
		for _, name := range p.Names {
			if iface, ok := byName[name]; ok {
				interfaces = append(interfaces, iface)
				delete(byName, name)
			} else {
				log.Logf("WARNING", "Interface %q missing or duplicated", name)
			}
		}
	}
	var result []binding
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			if p.EffectiveMode() == "manual" {
				log.Logf("WARNING", "Skipping down or loopback interface %q", iface.Name)
			}
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			log.Logf("WARNING", "Interface %q addresses: %v", iface.Name, err)
			continue
		}
		before := len(result)
		for _, addr := range addrs {
			subnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := subnet.IP.To4()
			if ip != nil && ip.IsGlobalUnicast() {
				result = append(result, binding{iface.Name, iface.Index, ip})
			}
		}
		if before == len(result) {
			log.Logf("DEBUG", "Skipping interface %q without usable IPv4", iface.Name)
		}
	}
	if len(result) == 0 {
		log.Logf("WARNING", "No eligible IPv4 interfaces in %s mode", p.EffectiveMode())
		return nil, fmt.Errorf("%w: no eligible IPv4 interfaces", ErrNoLoginHost)
	}
	return result, nil
}

type networkPath struct {
	binding
	httpClient *http.Client
}

func (p InterfacePolicy) openPaths(e Endpoints, log Logger) ([]*networkPath, error) {
	bindings, err := p.bindings(log)
	if err != nil {
		return nil, err
	}
	var paths []*networkPath
	for _, b := range bindings {
		dialer := &net.Dialer{Timeout: max(requestTimeout, e.ProbeTimeout, e.StatusTimeout)}
		if b.index != 0 {
			dialer.LocalAddr = &net.TCPAddr{IP: b.ip}
			dialer.Control = func(_, _ string, raw syscall.RawConn) error {
				var bindErr error
				if err := raw.Control(func(fd uintptr) { bindErr = bindSocket(fd, b) }); err != nil {
					return err
				}
				return bindErr
			}
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		transport.DialContext = dialer.DialContext
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, err
		}
		paths = append(paths, &networkPath{binding: b, httpClient: &http.Client{
			Jar: jar, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}})
	}
	return paths, nil
}
