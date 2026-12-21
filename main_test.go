package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hdu-srun-login/internal/srun"
)

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestStatusTimeoutConfig(t *testing.T) {
	const base = "username: u\npassword: p\nprobe_timeout: 3s\nstatus_timeout: "
	for value, want := range map[string]time.Duration{"''": 5 * time.Second, "750ms": 750 * time.Millisecond} {
		cfg, err := loadConfig(writeTempConfig(t, base+value))
		if err != nil {
			t.Fatal(err)
		}
		e, err := validateConfig(cfg)
		if err != nil || e.StatusTimeout != want || e.ProbeTimeout != 3*time.Second {
			t.Fatalf("%q: %+v, %v", value, e, err)
		}
	}
	for _, value := range []string{"0s", "-1s", "bad"} {
		if _, err := loadConfig(writeTempConfig(t, base+value)); err == nil || !strings.Contains(err.Error(), "status_timeout") {
			t.Fatalf("expected status_timeout error for %q", value)
		}
	}
}

func TestProbeTimeoutConfig(t *testing.T) {
	const base = "username: u\npassword: p\n"
	for value, want := range map[string]time.Duration{"": 5 * time.Second, "probe_timeout: ''": 5 * time.Second, "probe_timeout: 1500ms": 1500 * time.Millisecond} {
		cfg, err := loadConfig(writeTempConfig(t, base+value))
		if err != nil {
			t.Fatal(err)
		}
		e, err := validateConfig(cfg)
		if err != nil || e.ProbeTimeout != want {
			t.Fatalf("%q: %v, %v", value, e.ProbeTimeout, err)
		}
	}
	for _, value := range []string{"0s", "-1s", "bad"} {
		if _, err := loadConfig(writeTempConfig(t, base+"probe_timeout: "+value)); err == nil || !strings.Contains(err.Error(), "probe_timeout") {
			t.Fatalf("expected probe_timeout error for %q", value)
		}
	}
}

func TestLoadConfigReadsSingleAccount(t *testing.T) {
	path := writeTempConfig(t, `
username: "user1"
password: "pass1"
check_interval: "30s"
network_detection: true
log:
  flush: true
`)

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig error = %v", err)
	}
	if cfg.Username != "user1" || cfg.Password != "pass1" {
		t.Fatalf("auth = %q/%q, want user1/pass1", cfg.Username, cfg.Password)
	}
	if cfg.CheckInterval != "30s" {
		t.Fatalf("check interval = %q, want 30s", cfg.CheckInterval)
	}
	if !cfg.NetworkDetection {
		t.Fatal("network detection = false, want true")
	}
	if !cfg.Log.Flush {
		t.Fatal("log flush = false, want true")
	}
}

func TestDefaultConfigDisablesNetworkDetection(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.NetworkDetection {
		t.Fatal("network detection default = true, want false")
	}
}

func TestConfigEndpointDefaultsAndOverrides(t *testing.T) {
	for _, tc := range []struct{ name, ext, body, login, portal string }{
		{"omitted", ".yaml", "", srun.DefaultLoginIP, srun.DefaultPortalIP},
		{"empty", ".yaml", "login_ip: ''\nportal_ip: ''\n", srun.DefaultLoginIP, srun.DefaultPortalIP},
		{"partial", ".yaml", "login_ip: 10.0.0.1\n", "10.0.0.1", srun.DefaultPortalIP},
		{"yaml", ".yaml", "login_ip: 10.0.0.1\nportal_ip: 10.0.0.2\n", "10.0.0.1", "10.0.0.2"},
		{"json", ".json", "{\"username\":\"u\",\"password\":\"p\",\"login_ip\":\"10.0.0.1\",\"portal_ip\":\"10.0.0.2\"}", "10.0.0.1", "10.0.0.2"},
		{"json empty", ".json", "{\"username\":\"u\",\"password\":\"p\",\"login_ip\":\"\",\"portal_ip\":\"\"}", srun.DefaultLoginIP, srun.DefaultPortalIP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.ext == ".yaml" {
				body = "username: u\npassword: p\n" + body
			}
			path := filepath.Join(t.TempDir(), "config"+tc.ext)
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.LoginIP != tc.login || cfg.PortalIP != tc.portal {
				t.Fatalf("endpoints = %q, %q", cfg.LoginIP, cfg.PortalIP)
			}
		})
	}
}

func TestConfigRejectsInvalidEndpoints(t *testing.T) {
	for _, field := range []string{"login_ip", "portal_ip"} {
		for _, value := range []string{"login.hdu.edu.cn", "http://192.168.112.30", "192.168.112.30:80", "999.1.1.1", "::1"} {
			t.Run(field+"/"+value, func(t *testing.T) {
				path := writeTempConfig(t, "username: u\npassword: p\n"+field+": "+value+"\n")
				if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), field) {
					t.Fatalf("error = %v", err)
				}
			})
		}
	}
}

func TestLoadConfigRequiresSingleAccount(t *testing.T) {
	path := writeTempConfig(t, `
check_interval: "30s"
`)

	if _, err := loadConfig(path); err == nil {
		t.Fatal("loadConfig error = nil, want missing username/password error")
	}
}

func TestLoadConfigRejectsLegacyAccountsOnly(t *testing.T) {
	path := writeTempConfig(t, `
accounts:
  - username: "user1"
    password: "pass1"
`)

	if _, err := loadConfig(path); err == nil {
		t.Fatal("loadConfig error = nil, want legacy accounts-only config to be rejected")
	}
}

func TestRunWithContextLogsInvalidConfig(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "app.log")
	configPath := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(`
log:
  log_file: "`+filepath.ToSlash(logPath)+`"
  flush: true
`), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	err := runWithContext(context.Background(), configPath, false, 0, 0, "")
	if err == nil {
		t.Fatal("runWithContext error = nil, want invalid config error")
	}

	content, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read app log: %v", readErr)
	}
	output := string(content)
	if !strings.Contains(output, "invalid config") || !strings.Contains(output, "username and password") {
		t.Fatalf("app log = %q, want invalid config details", output)
	}
}
func TestTimingConfig(t *testing.T) {
	const base = "username: u\npassword: p\n"
	cfg, err := loadConfig(writeTempConfig(t, base))
	if err != nil {
		t.Fatal(err)
	}
	o, err := validateConfig(cfg)
	if err != nil || o.debounce != time.Second || o.minInterval != 10*time.Second || o.pollInterval != 2*time.Second || o.unreachable != 10*time.Minute || len(o.backoff) != 6 {
		t.Fatalf("defaults %+v %v", o, err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	err = os.WriteFile(path, []byte(`{"username":"u","password":"p","login_backoff":["3s","7s"],"network_debounce":"250ms","network_min_interval":"5s","network_poll_interval":"3s","unreachable_interval":"1m"}`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	o, err = validateConfig(cfg)
	if err != nil || o.debounce != 250*time.Millisecond || o.minInterval != 5*time.Second || o.pollInterval != 3*time.Second || o.unreachable != time.Minute || len(o.backoff) != 2 || o.backoff[1] != 7*time.Second {
		t.Fatalf("custom %+v %v", o, err)
	}
	for _, line := range []string{"login_backoff: []", "login_backoff: [1s, 0s]", "login_backoff: [2s, 1s]", "login_backoff: [bad]", "network_poll_interval: 0s", "network_debounce: -1s", "network_min_interval: bad", "unreachable_interval: 0s"} {
		if _, err := loadConfig(writeTempConfig(t, base+line)); err == nil || !strings.Contains(err.Error(), strings.Split(line, ":")[0]) {
			t.Errorf("%s: %v", line, err)
		}
	}
}
